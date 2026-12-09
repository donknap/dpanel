package app

import (
	"github.com/donknap/dpanel/common/entity"
	"github.com/donknap/dpanel/common/service/compose"
)

type ComposeDeployOption struct {
	compose.DeployOption
	Id         string `json:"id" binding:"required"`
	CreatePath bool   `json:"createPath"`
}

type ComposeDetailResult struct {
	Detail        *entity.Compose            `json:"detail"`
	WorkingDir    string                     `json:"workingDir"`
	Yaml          [2]string                  `json:"yaml"`
	ContainerList []*compose.ContainerResult `json:"containerList"`
	Project       struct {
		Name     string `json:"name"`
		Services map[string]struct {
			Image string `json:"image"`
		} `json:"services"`
	} `json:"project"`
}
