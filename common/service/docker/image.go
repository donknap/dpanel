package docker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	ioFs "io/fs"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
	"github.com/donknap/dpanel/common/function"
	dockerTypes "github.com/donknap/dpanel/common/service/docker/types"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	registrySdk "github.com/we7coreteam/registry-go-sdk"
)

type ImagePullOption struct {
	Registry   dockerTypes.Registry
	Platform   string
	OnProgress func(map[string]*dockerTypes.PullProgress)
}

type ImagePushOption struct {
	Registry   dockerTypes.Registry
	All        bool
	Platform   *ocispec.Platform
	OnProgress func(map[string]*dockerTypes.PullProgress)
}

const (
	ImageFilterLabel     = "label"
	ImageFilterBefore    = "before"
	ImageFilterReference = "reference"
)

type imageProgressReader struct {
	progressItems    map[string]*dockerTypes.PullProgress
	lastProgressTime time.Time
	onProgress       func(map[string]*dockerTypes.PullProgress)
}

func (self Client) ImagePull(ctx context.Context, imageName string, option ImagePullOption) (*function.Tag, error) {
	originalImageName := function.ImageTag(imageName)
	originalTag := originalImageName.Uri()
	if tag, _, ok := strings.Cut(originalTag, "@"); ok {
		originalTag = tag
	}
	imageNameDetail := *originalImageName
	registryConfig := option.Registry
	if registryConfig.Address == "" {
		registryConfig.Address = imageNameDetail.Registry
	}

	proxyAddressList, sourceAddress := registryConfig.APIAddresses()
	registryOptionList := make([]registrySdk.Option, 0, len(proxyAddressList)+1)
	for _, address := range proxyAddressList {
		registryOptionList = append(registryOptionList, registrySdk.WithServer(address, "", ""))
	}
	registryOptionList = append(registryOptionList, registrySdk.WithRepository(imageNameDetail.BaseName, imageNameDetail.Version))
	proxyAddressList = proxyAddressList[:0]
	for proxyServer := range registrySdk.New(registryOptionList...).GetAvailableServers() {
		proxyAddressList = append(proxyAddressList, proxyServer.Url)
	}
	if sourceAddress != "" {
		proxyAddressList = append(proxyAddressList, sourceAddress)
	}

	for index, address := range proxyAddressList {
		imageNameDetail.Registry = function.RegistryReference(address)
		pullOption := image.PullOptions{Platform: option.Platform}
		if sourceAddress != "" && index == len(proxyAddressList)-1 {
			pullOption.RegistryAuth = registryConfig.Auth
		}
		slog.Debug("image pull", "image", originalImageName.Uri(), "address", imageNameDetail.Registry, "environment", self.Name, "platform", option.Platform)
		pullCtx, cancel := context.WithCancelCause(ctx)
		timeoutErr := fmt.Errorf("no image pull response data within 1 minute: %w", context.DeadlineExceeded)
		timer := time.AfterFunc(time.Minute, func() { cancel(timeoutErr) })
		out, err := self.Client.ImagePull(pullCtx, imageNameDetail.Uri(), pullOption)
		if err == nil {
			stopClose := context.AfterFunc(pullCtx, func() { _ = out.Close() })
			// 响应头不算拉取数据；首字节保留给后续进度解码。
			stream := bufio.NewReader(out)
			_, err = stream.Peek(1)
			if !timer.Stop() {
				cancel(timeoutErr)
			}
			if err == nil {
				err = (&imageProgressReader{onProgress: option.OnProgress}).read(pullCtx, stream)
			}
			stopClose()
			_ = out.Close()
		}
		timer.Stop()
		if pullCtx.Err() != nil {
			err = context.Cause(pullCtx)
		}
		cancel(nil)
		if ctx.Err() != nil {
			return originalImageName, ctx.Err()
		}
		if err != nil {
			if index == len(proxyAddressList)-1 {
				return originalImageName, fmt.Errorf("pull image from %s: %w", imageNameDetail.Registry, err)
			}
			slog.Warn("image pull failed", "error", err)
			continue
		}
		if imageNameDetail.Uri() == originalTag {
			return originalImageName, nil
		}
		if err = self.Client.ImageTag(ctx, imageNameDetail.Uri(), originalTag); err == nil {
			return originalImageName, nil
		}
		if ctx.Err() != nil {
			return originalImageName, ctx.Err()
		}
		if index == len(proxyAddressList)-1 {
			return originalImageName, fmt.Errorf("tag image from %s as %s: %w", imageNameDetail.Registry, originalTag, err)
		}
		slog.Warn("image tag failed", "error", err)
	}
	return originalImageName, errors.New("image pull failed: no registry address")
}

func (self Client) ImagePush(ctx context.Context, imageName string, option ImagePushOption) error {
	imageNameDetail := function.ImageTag(imageName)
	registryAuth := ""
	if targetAddress, err := function.ParseURL(imageNameDetail.Registry); err == nil {
		if sourceAddress, err := function.ParseURL(option.Registry.Address); err == nil && strings.EqualFold(targetAddress.Host, sourceAddress.Host) {
			registryAuth = option.Registry.Auth
		}
	}

	// 推送只访问镜像中指定的目标仓库，不使用代理地址，也不做地址回退；
	// 源仓库权限只允许用于同一个源仓库地址。
	reader, err := self.Client.ImagePush(ctx, imageName, image.PushOptions{
		All:          option.All,
		RegistryAuth: registryAuth,
		Platform:     option.Platform,
	})
	if err != nil {
		return err
	}
	if reader == nil {
		return errors.New("docker image response stream is empty")
	}
	defer reader.Close()
	stopClose := context.AfterFunc(ctx, func() { _ = reader.Close() })
	defer stopClose()

	progressReader := imageProgressReader{onProgress: option.OnProgress}
	return progressReader.read(ctx, reader)
}

func (self *imageProgressReader) read(ctx context.Context, reader io.Reader) error {
	self.progressItems = make(map[string]*dockerTypes.PullProgress)
	self.lastProgressTime = time.Now()
	decoder := json.NewDecoder(reader)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		progress := dockerTypes.ImageProgress{}
		err := decoder.Decode(&progress)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if progress.ErrorDetail.Message != "" {
			return errors.New(progress.ErrorDetail.Message)
		}
		if self.progressItems[progress.Id] == nil {
			self.progressItems[progress.Id] = &dockerTypes.PullProgress{}
		}
		if progress.ProgressDetail.Total > 0 && progress.Status == "Downloading" {
			self.progressItems[progress.Id].Downloading = math.Floor((progress.ProgressDetail.Current / progress.ProgressDetail.Total) * 100)
		}
		if progress.ProgressDetail.Total > 0 && progress.Status == "Extracting" {
			self.progressItems[progress.Id].Extracting = math.Floor((progress.ProgressDetail.Current / progress.ProgressDetail.Total) * 100)
		}
		if progress.ProgressDetail.Total > 0 && progress.Status == "Pushing" {
			self.progressItems[progress.Id].Downloading = math.Floor((progress.ProgressDetail.Current / progress.ProgressDetail.Total) * 100)
		}
		if progress.Status == "Download complete" {
			self.progressItems[progress.Id].Downloading = 100
		}
		if progress.Status == "Pull complete" || progress.Status == "Already exists" ||
			progress.Status == "Pushed" || progress.Status == "Layer already exists" {
			self.progressItems[progress.Id].Extracting = 100
			self.progressItems[progress.Id].Downloading = 100
		}
		if self.onProgress != nil && time.Since(self.lastProgressTime) >= time.Second {
			self.broadcast()
			self.lastProgressTime = time.Now()
		}
	}
	self.broadcast()
	return nil
}

func (self *imageProgressReader) broadcast() {
	if self.onProgress == nil {
		return
	}
	progressSnapshot := make(map[string]*dockerTypes.PullProgress, len(self.progressItems))
	for id, item := range self.progressItems {
		progressSnapshot[id] = &dockerTypes.PullProgress{
			Downloading: item.Downloading,
			Extracting:  item.Extracting,
		}
	}
	self.onProgress(progressSnapshot)
}

func (self Client) ImageLoadFsFile(ctx context.Context, file ioFs.File) error {
	reader, err := self.Client.ImageLoad(ctx, file, client.ImageLoadWithQuiet(false))
	if err != nil {
		return err
	}
	defer reader.Body.Close()

	_, err = io.Copy(io.Discard, reader.Body)
	if err != nil {
		return err
	}
	return nil
}

func (self Client) ImageRemove(ctx context.Context, filter filters.Args) error {
	if filter.Len() == 0 {
		return errors.New("image remove filter is empty")
	}
	imageList, err := self.Client.ImageList(ctx, image.ListOptions{
		All:     true,
		Filters: filter,
	})
	if err != nil {
		return err
	}
	for _, item := range imageList {
		for _, tag := range item.RepoTags {
			_, err = self.Client.ImageRemove(ctx, tag, image.RemoveOptions{})
			if err != nil && !errdefs.IsNotFound(err) {
				return err
			}
		}
		_, err = self.Client.ImageRemove(ctx, item.ID, image.RemoveOptions{PruneChildren: true})
		if err != nil && !errdefs.IsNotFound(err) {
			return err
		}
	}
	return nil
}
