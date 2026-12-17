package controller

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/docker/docker/api/types/filters"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/docker"
	"github.com/donknap/dpanel/common/service/docker/types"
	"github.com/donknap/dpanel/common/service/ws"
	"github.com/gin-gonic/gin"
)

func (self Container) GetStatInfo(http *gin.Context) {
	type ParamsValidate struct {
		Id string `json:"id" binding:"required"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}
	_, err := docker.Sdk.Client.ContainerInspect(docker.Sdk.Ctx, params.Id)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	progress, owner, err := ws.NewFdProgressPip(http, docker.Sdk.Name, fmt.Sprintf(ws.MessageTypeContainerStat, params.Id))
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	if !owner {
		self.JsonSuccessResponse(http)
		return
	}
	defer progress.Close()
	response, err := docker.Sdk.ContainerStats(progress.Context(), types.ContainerStatsOption{
		Stream:  true,
		Filters: filters.NewArgs(filters.Arg(docker.ContainerFilterID, params.Id)),
	})
	if err != nil {
		if progress.Context().Err() == context.Canceled {
			self.JsonSuccessResponse(http)
			return
		}
		self.JsonResponseWithError(http, err, 500)
		return
	}
	for {
		select {
		case <-http.Request.Context().Done():
			return
		case <-progress.Done():
			self.JsonSuccessResponse(http)
			return
		case list, ok := <-response:
			if !ok {
				self.JsonSuccessResponse(http)
				return
			}
			if !function.IsEmptyArray(list) {
				progress.BroadcastMessage(list[0])
			}
		}
	}
}

func (self Container) GetProcessInfo(http *gin.Context) {
	type ParamsValidate struct {
		Id string `json:"id" binding:"required"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}

	psInfo, err := docker.Sdk.Client.ContainerTop(docker.Sdk.Ctx, params.Id, nil)
	if err != nil {
		slog.Warn("container process query failed", "containerId", params.Id, "error", err)
		psInfo.Titles = []string{}
		psInfo.Processes = [][]string{}
	}
	self.JsonResponseWithoutError(http, gin.H{
		"list": psInfo,
	})
	return
}
