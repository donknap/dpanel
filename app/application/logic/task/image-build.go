package task

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"

	"github.com/donknap/dpanel/app/application/logic"
	"github.com/donknap/dpanel/common/accessor"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/docker"
	"github.com/donknap/dpanel/common/service/docker/build"
	"github.com/donknap/dpanel/common/service/docker/types"
	"github.com/donknap/dpanel/common/service/ws"
	"github.com/donknap/dpanel/common/types/define"
)

func (self Docker) Build(sdk *docker.Client, wsBuffer *ws.ProgressPip, task accessor.ImageSettingOption) (string, string, error) {
	options := []build.Option{
		build.WithSdk(sdk),
		build.WithContext(wsBuffer.Context()),
		build.WithDockerFilePath(task.BuildDockerfileName),
		build.WithTag(function.PluckArrayWalk(task.Tags, func(item accessor.ImageSettingTag) (string, bool) {
			return item.Uri(), true
		})...),
		build.WithArgs(task.BuildArgs...),
		build.WithPull(task.BuildPull),
		build.WithLabels(task.BuildLabels...),
	}
	// 未记录构建类型的旧任务，仅在目录是唯一构建源时上传本地文件。
	if task.BuildType == "path" || (task.BuildType == "" && task.BuildPath != "" &&
		task.BuildGit == "" && task.BuildZip == "" && task.BuildDockerfileContent == "") {
		options = append(options, build.WithPath(task.BuildPath))
	} else {
		options = append(options,
			build.WithDockerFileContent([]byte(task.BuildDockerfileContent)),
			build.WithGitUrl(task.BuildGit),
			build.WithZipFilePath(task.BuildDockerfileRoot, task.BuildZip),
		)
	}
	b, err := build.New(options...)
	if err != nil {
		return "", "", err
	}
	defer func() {
		if err := b.Close(); err != nil {
			slog.Warn("image build context cleanup", "error", err)
		}
	}()
	stopBuildCancel := context.AfterFunc(wsBuffer.Context(), func() {
		if err := sdk.Client.BuildCancel(sdk.Ctx, b.GetBuildId()); err != nil {
			slog.Error("image build cancel", "error", err)
		}
	})
	defer stopBuildCancel()
	response, err := b.Execute()
	if err != nil {
		return "", "", err
	}
	stopResponseClose := context.AfterFunc(wsBuffer.Context(), func() {
		_ = response.Body.Close()
	})
	defer stopResponseClose()
	defer func() {
		if err := response.Body.Close(); err != nil {
			slog.Error("image build response close", "error", err)
		}
	}()

	log := new(bytes.Buffer)
	decoder := json.NewDecoder(io.TeeReader(response.Body, log))
	legacyID := ""
	imageID := ""
	legacySuccess := regexp.MustCompile(`(?m)^Successfully built\s+([a-f0-9]+)\s*$`)
	for {
		msg := struct {
			types.ImageProgress
			Error string `json:"error"`
			Aux   struct {
				ID string `json:"ID"`
			} `json:"aux"`
		}{}
		if err = decoder.Decode(&msg); err == io.EOF {
			break
		} else if err != nil {
			err = fmt.Errorf("read image build response: %w", err)
			wsBuffer.BroadcastMessage(function.ConsoleWriteError(err.Error()))
			return log.String(), "", function.ErrorMessage(define.ErrorMessageCommonDeployIncorrect)
		}
		buildErr := msg.ErrorDetail.Message
		if buildErr == "" {
			buildErr = msg.Error
		}
		if buildErr != "" {
			wsBuffer.BroadcastMessage(buildErr)
			return log.String(), "", function.ErrorMessage(define.ErrorMessageCommonDeployIncorrect)
		}
		if msg.Aux.ID != "" {
			imageID = msg.Aux.ID
		}
		if matches := legacySuccess.FindStringSubmatch(msg.Stream); len(matches) > 1 {
			legacyID = matches[1]
		}
		if msg.Id != "" {
			wsBuffer.BroadcastMessage(fmt.Sprintf("\r%s: %s", msg.Id, msg.Progress))
		} else if msg.Stream != "" {
			wsBuffer.BroadcastMessage(msg.Stream)
		}
	}
	if imageID == "" {
		imageID = legacyID
	}
	if imageID == "" {
		err = errors.New("image build response did not include an image ID")
		wsBuffer.BroadcastMessage(function.ConsoleWriteError(err.Error()))
		return log.String(), "", function.ErrorMessage(define.ErrorMessageCommonDeployIncorrect)
	}
	if task.BuildEnablePush {
		for _, tag := range task.Tags {
			if err = wsBuffer.Context().Err(); err != nil {
				return log.String(), imageID, err
			}
			registryConfig := logic.Image{}.GetRegistryConfig(tag.Registry)
			wsBuffer.BroadcastMessage("\r\nPushing " + tag.Uri() + "\r\n")
			err = sdk.ImagePush(wsBuffer.Context(), tag.Uri(), docker.ImagePushOption{
				Registry: *registryConfig,
				OnProgress: func(items map[string]*types.PullProgress) {
					for layer, item := range items {
						if item != nil {
							wsBuffer.BroadcastMessage(fmt.Sprintf("\r%s: %.0f%%", layer, max(item.Downloading, item.Extracting)))
						}
					}
				},
			})
			if err != nil {
				return log.String(), imageID, err
			}
		}
	}
	return log.String(), imageID, nil
}
