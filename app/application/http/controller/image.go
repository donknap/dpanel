package controller

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
	"github.com/docker/go-units"
	logic2 "github.com/donknap/dpanel/app/common/logic"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/docker"
	"github.com/donknap/dpanel/common/service/docker/types"
	"github.com/donknap/dpanel/common/service/notice"
	"github.com/donknap/dpanel/common/service/storage"
	sourcesync "github.com/donknap/dpanel/common/service/sync"
	"github.com/donknap/dpanel/common/service/ws"
	"github.com/donknap/dpanel/common/types/define"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/mholt/archives"
	"github.com/we7coreteam/w7-rangine-go/v2/src/http/controller"
)

type Image struct {
	controller.Abstract
}

func (self Image) ImportByContainerTar(http *gin.Context) {
	type ParamsValidate struct {
		Tar        string          `json:"tar" binding:"required"`
		Tag        []*function.Tag `json:"tag" binding:"required"`
		Registry   string          `json:"registry"`
		Cmd        string          `json:"cmd"`
		Entrypoint string          `json:"entrypoint"`
		WorkDir    string          `json:"workDir"`
		User       string          `json:"user"`
		Expose     []string        `json:"expose"`
		Env        []string        `json:"env"`
		Volume     []string        `json:"volume"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}
	tag := params.Tag[0].Name
	if params.Tag[0].Registry != "" {
		tag = params.Tag[0].Registry + "/" + tag
	}
	imageNameDetail := function.ImageTag(tag)
	imageInfo, err := docker.Sdk.Client.ImageInspect(docker.Sdk.Ctx, imageNameDetail.Uri())
	if err == nil && imageInfo.ID != "" {
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageCommonIdAlreadyExists, "name", imageNameDetail.Uri()), 500)
		return
	}
	containerTar, err := os.Open(storage.Local{}.GetSaveRealPath(params.Tar))
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	defer containerTar.Close()
	change := make([]string, 0)
	if params.Cmd != "" {
		change = append(change, "CMD "+params.Cmd)
	}
	if params.Entrypoint != "" {
		change = append(change, "ENTRYPOINT "+params.Entrypoint)
	}
	if params.WorkDir != "" {
		change = append(change, "WORKDIR "+params.WorkDir)
	}
	if params.User != "" {
		change = append(change, "USER "+params.User)
	}
	for _, port := range params.Expose {
		change = append(change, "EXPOSE "+port)
	}
	for _, env := range params.Env {
		change = append(change, "ENV "+env)
	}
	for _, volume := range params.Volume {
		change = append(change, "VOLUME "+volume)
	}
	out, err := docker.Sdk.Client.ImageImport(docker.Sdk.Ctx, image.ImportSource{
		Source:     containerTar,
		SourceName: "-",
	}, imageNameDetail.Uri(), image.ImportOptions{
		Changes: change,
	})
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	defer out.Close()

	_, err = io.Copy(os.Stdout, out)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	_ = os.Remove(storage.Local{}.GetSaveRealPath(params.Tar))
	self.JsonSuccessResponse(http)
	return
}

func (self Image) ImportByImageTar(http *gin.Context) {
	type ParamsValidate struct {
		LocalUrl  []string `json:"localUrl"`
		RemoteUrl []string `json:"remoteUrl"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}

	wsBuffer := ws.NewProgressPip(ws.MessageTypeImageImport)
	defer wsBuffer.Close()

	importImageTag := make([]string, 0)
	wsBuffer.OnWrite = func(p string) error {
		slog.Debug("docker", "image build task", p)

		newReader := bufio.NewReader(bytes.NewReader([]byte(p)))
		for {
			line, _, err := newReader.ReadLine()
			if err == io.EOF {
				break
			}
			msg := types.ImageProgress{}
			if err = json.Unmarshal(line, &msg); err == nil {
				if msg.Stream != "" && strings.Contains(msg.Stream, "Loaded image:") {
					if _, after, exists := strings.Cut(msg.Stream, "Loaded image: "); exists {
						importImageTag = append(importImageTag, after)
					}
				}
				if msg.ErrorDetail.Message != "" {
					return errors.New(msg.ErrorDetail.Message)
				}
			} else {
				slog.Error("docker", "image build task", err, "data", p)
				return err
			}
		}
		return nil
	}

	tarPathList := make([]string, 0)
	remoteTempPathList := make([]string, 0)
	defer func() {
		for _, tempPath := range remoteTempPathList {
			_ = os.Remove(tempPath)
		}
	}()
	if !function.IsEmptyArray(params.RemoteUrl) {
		for _, s := range params.RemoteUrl {
			err := func() error {
				tempFile, err := storage.Local{}.CreateTempFile("")
				if err != nil {
					return err
				}
				remoteTempPathList = append(remoteTempPathList, tempFile.Name())
				if err = tempFile.Close(); err != nil {
					return err
				}
				if err = sourcesync.ByUrl(http.Request.Context(), s, tempFile.Name(), sourcesync.UrlOption{}); err != nil {
					return err
				}
				tarPathList = append(tarPathList, tempFile.Name())
				return nil
			}()
			if err != nil {
				self.JsonResponseWithError(http, err, 500)
				return
			}
		}
	}

	if !function.IsEmptyArray(params.LocalUrl) {
		for _, s := range params.LocalUrl {
			tarPathList = append(tarPathList, storage.Local{}.GetSaveRealPath(s))
		}
	}

	for _, s := range tarPathList {
		err := func() error {
			var imageStreamFile *os.File
			mimeType, err := docker.Sdk.OciMimeType(docker.Sdk.Ctx, s)
			// 因为 windows 调用 oci 库的时候会报路径错误，包含了冒号（：）所以这里如果是 windows 则回退到 docker 逻辑上
			if runtime.GOOS != "windows" && err == nil && strings.Contains(mimeType, "application/vnd.oci") {
				imageStreamFile, err = docker.Sdk.OciToDockerTar(docker.Sdk.Ctx, s)
				if errors.Is(err, docker.ErrOciArchiveNotSplittable) {
					slog.Debug("oci image import fallback docker load", "reason", err.Error())
					imageStreamFile, err = os.Open(s)
					if err != nil {
						return err
					}
				} else if err != nil {
					return err
				}
			} else {
				imageStreamFile, err = os.Open(s)
				if err != nil {
					return err
				}
			}

			defer func() {
				if imageStreamFile != nil {
					_ = imageStreamFile.Close()
					_ = os.Remove(imageStreamFile.Name())
				}
			}()

			response, err := docker.Sdk.Client.ImageLoad(docker.Sdk.Ctx, imageStreamFile, client.ImageLoadWithQuiet(false))
			if err != nil {
				return err
			}
			defer func() {
				if response.Body.Close() != nil {
					slog.Error("docker", "image import ", err)
				}
			}()
			_, err = io.Copy(wsBuffer, response.Body)
			return nil
		}()
		if err != nil {
			self.JsonResponseWithError(http, err, 500)
			return
		}
	}

	_ = notice.Message{}.Info(".imageImport", "name", strings.Join(importImageTag, ", "))
	self.JsonResponseWithoutError(http, gin.H{
		"tag": importImageTag,
	})
	return
}

func (self Image) GetList(http *gin.Context) {
	type ParamsValidate struct {
		Tag string `json:"tag" binding:"omitempty"`
		Use int    `json:"use"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}

	var result []image.Summary
	imageList, err := docker.Sdk.Client.ImageList(docker.Sdk.Ctx, image.ListOptions{
		All:       false,
		Manifests: true,
	})
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	containerList, _ := docker.Sdk.Client.ContainerList(docker.Sdk.Ctx, container.ListOptions{
		All: true,
	})

	for key, summary := range imageList {
		if imageList[key].Containers == -1 {
			imageList[key].Containers = 0
			for _, cItem := range containerList {
				if cItem.ImageID == summary.ID {
					imageList[key].Containers += 1
				}
			}
		}

		if len(summary.RepoTags) == 0 {
			if len(summary.RepoDigests) != 0 {
				noneTag := strings.Split(summary.RepoDigests[0], "@")
				imageList[key].RepoTags = append(summary.RepoTags, noneTag[0]+":none")
			} else {
				imageList[key].RepoTags = append(summary.RepoTags, "none")
			}
		}

		imageDetail, err := docker.Sdk.Client.ImageInspect(docker.Sdk.Ctx, summary.ID)
		if err == nil {
			if summary.Labels == nil {
				imageList[key].Labels = make(map[string]string)
			}
			imageList[key].Labels["com.dpanel.image.arch"] = imageDetail.Architecture
		}
	}

	if params.Tag != "" {
		result = function.PluckArrayWalk(imageList, func(item image.Summary) (image.Summary, bool) {
			for _, tag := range item.RepoTags {
				if strings.Contains(tag, params.Tag) {
					return item, true
				}
			}
			if strings.Contains(item.ID, params.Tag) {
				return item, true
			}
			return item, false
		})
	} else {
		result = imageList
	}

	if params.Use > 0 {
		result = function.PluckArrayWalk(result, func(i image.Summary) (image.Summary, bool) {
			if params.Use == 1 && i.Containers > 0 {
				return i, true
			}
			if params.Use == 2 && i.Containers == 0 {
				return i, true
			}
			return image.Summary{}, false
		})
	}

	self.JsonResponseWithoutError(http, gin.H{
		"list": result,
	})
	return
}

func (self Image) GetDetail(http *gin.Context) {
	type ParamsValidate struct {
		Md5       string `json:"md5" binding:"required"`
		ShowLayer bool   `json:"showLayer"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}
	var err error

	imageDetail, err := docker.Sdk.Client.ImageInspect(docker.Sdk.Ctx, params.Md5)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}

	layer := make([]image.HistoryResponseItem, 0)
	if params.ShowLayer {
		layer, err = docker.Sdk.Client.ImageHistory(docker.Sdk.Ctx, params.Md5)
		if err != nil {
			slog.Warn("image history query failed", "imageId", imageDetail.ID, "error", err)
			layer = make([]image.HistoryResponseItem, 0)
		}
	}

	self.JsonResponseWithoutError(http, gin.H{
		"layer": layer,
		"info":  imageDetail,
	})
	return
}

func (self Image) Delete(http *gin.Context) {
	type ParamsValidate struct {
		Md5 []string `json:"md5" binding:"required"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}

	if !function.IsEmptyArray(params.Md5) {
		for _, sha := range params.Md5 {
			imageInfo, err := docker.Sdk.Client.ImageInspect(docker.Sdk.Ctx, sha)
			if err != nil {
				self.JsonResponseWithError(http, err, 500)
				return
			}
			force := false
			// 如果镜像没有被使用，包含之个 tag 时需要增加 force 参数
			if len(imageInfo.RepoTags) > 1 {
				if list, err := docker.Sdk.ContainerList(docker.Sdk.Ctx, container.ListOptions{
					All:     true,
					Filters: filters.NewArgs(filters.Arg(docker.ContainerFilterAncestor, sha)),
				}); err == nil && len(list) == 0 {
					force = true
				}
			}
			_, err = docker.Sdk.Client.ImageRemove(docker.Sdk.Ctx, sha, image.RemoveOptions{
				PruneChildren: true,
				Force:         force,
			})
			if err != nil {
				self.JsonResponseWithError(http, err, 500)
				return
			}
		}
	}
	self.JsonSuccessResponse(http)
	return
}

func (self Image) Prune(http *gin.Context) {
	type ParamsValidate struct {
		EnableUnuseTag    bool `json:"enableUnuseTag"`
		EnableDependImage bool `json:"enableDependImage"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}
	// 清理未使用的 tag 时，直接调用 Prune 处理
	// 只清理未使用镜像时，需要手动删除，避免 tag 被删除
	if params.EnableUnuseTag && params.EnableDependImage {
		filter := filters.NewArgs()
		filter.Add("dangling", "0")
		res, err := docker.Sdk.Client.ImagesPrune(docker.Sdk.Ctx, filter)
		if err != nil {
			self.JsonResponseWithError(http, err, 500)
			return
		}
		_ = notice.Message{}.Info(".imagePrune", "size", units.HumanSize(float64(res.SpaceReclaimed)), "count", fmt.Sprintf("%d", len(res.ImagesDeleted)))
	} else {
		var deleteImageSpaceReclaimed int64 = 0
		deleteImageTotal := 0
		useImageList := make([]string, 0)
		if containerList, err := docker.Sdk.Client.ContainerList(docker.Sdk.Ctx, container.ListOptions{
			All: true,
		}); err == nil {
			useImageList = function.PluckArrayWalk(containerList, func(item container.Summary) (string, bool) {
				return item.ImageID, true
			})
		} else {
			self.JsonResponseWithError(http, err, 500)
			return
		}
		if imageList, err := docker.Sdk.Client.ImageList(docker.Sdk.Ctx, image.ListOptions{
			All: true,
		}); err == nil {
			dependImageList := make([]string, 0)
			for _, item := range imageList {
				if history, err := docker.Sdk.Client.ImageHistory(docker.Sdk.Ctx, item.ID); err == nil {
					for _, historyItem := range history {
						if historyItem.ID != "" && historyItem.ID != item.ID {
							dependImageList = append(dependImageList, historyItem.ID)
						}
					}
				}
			}
			for _, item := range imageList {
				isDependImage := function.InArray(dependImageList, item.ID)
				if function.InArray(useImageList, item.ID) {
					continue
				}
				if isDependImage && !params.EnableDependImage {
					continue
				}
				deleteImageSpaceReclaimed += item.Size
				deleteImageTotal += 1
				// 删除镜像的 tag、digest 后，再尝试删除镜像本身
				imageReferences := append(item.RepoTags, item.RepoDigests...)
				imageReferences = append(imageReferences, item.ID)
				for _, tag := range imageReferences {
					_, err = docker.Sdk.Client.ImageRemove(docker.Sdk.Ctx, tag, image.RemoveOptions{
						PruneChildren: true,
					})
					if err != nil {
						slog.Debug("image prune image remove", "error", err)
					}
				}
			}
		}
		_ = notice.Message{}.Info(".imagePrune", "size", units.HumanSize(float64(deleteImageSpaceReclaimed)), "count", fmt.Sprintf("%d", deleteImageTotal))
	}
	self.JsonSuccessResponse(http)
	return
}

func (self Image) Export(http *gin.Context) {
	type ParamsValidate struct {
		Md5            []string              `json:"md5" binding:"required"`
		DownloadOption logic2.DownloadOption `json:"downloadOption"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}
	if params.DownloadOption.Mode == logic2.DownloadModeStream {
		self.JsonResponseWithError(http, logic2.ErrDownloadStreamUnsupported, 400)
		return
	}

	sort.Strings(params.Md5)
	fileName := fmt.Sprintf("%s-%s.tar", strings.Join(function.PluckArrayWalk(params.Md5, func(i string) (string, bool) {
		imageDetail := function.ImageTag(i)
		return strings.ReplaceAll(imageDetail.ImageName, "-", "_"), true
	}), "-"), time.Now().Format(define.DateYmdHis))

	if params.DownloadOption.EnableCompress {
		fileName += ".gz"
	}

	sdk, err := docker.NewClientWithUser(http)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	out, err := sdk.Client.ImageSave(sdk.Ctx, params.Md5)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	defer func() {
		_ = out.Close()
	}()

	attach := logic2.Attach{}
	if params.DownloadOption.Mode == logic2.DownloadModeAndDelete {
		attach = logic2.Attach{FileName: fileName, ContentType: "application/octet-stream"}
		fileName = uuid.NewString()
	}
	exportSaveFile, err := storage.Local{}.CreateSaveFile(filepath.Join("export", "image", fileName))
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	if params.DownloadOption.EnableCompress {
		// 由于 zstd 是从 20 版本后才支持这里为了兼容还是保持 gz
		compression := archives.Gz{}
		var cw io.WriteCloser
		cw, err = compression.OpenWriter(exportSaveFile)
		if err == nil {
			_, err = io.Copy(cw, out)
			err = errors.Join(err, cw.Close())
		}
	} else {
		_, err = io.Copy(exportSaveFile, out)
	}
	err = errors.Join(err, exportSaveFile.Close())
	if err == nil {
		err = params.DownloadOption.SetExportExpireTime(exportSaveFile.Name())
	}
	var result *logic2.DownloadResult
	if err == nil {
		result, err = attach.PreDownload(exportSaveFile.Name(), params.DownloadOption)
	}
	if err != nil {
		if params.DownloadOption.Mode == logic2.DownloadModeAndDelete {
			err = errors.Join(err, os.Remove(exportSaveFile.Name()))
		}
		self.JsonResponseWithError(http, err, 500)
		return
	}
	self.JsonResponseWithoutError(http, result)
}
