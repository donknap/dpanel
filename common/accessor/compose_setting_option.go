package accessor

import (
	"fmt"

	"github.com/donknap/dpanel/common/service/compose"
	"github.com/donknap/dpanel/common/service/docker/types"
	"github.com/donknap/dpanel/common/types/define"
)

const (
	ComposeTypeText        = "text"
	ComposeTypeRemoteUrl   = "remoteUrl"
	ComposeTypeStoragePath = "storagePath"
	ComposeTypeOutPath     = "outPath"
	ComposeTypeStore       = "store"
	ComposeStatusWaiting   = "waiting"
	ComposeStatusDeploying = "deploying"
	ComposeStatusError     = "error"
)

var ComposeFileNameSuffix = []string{
	"docker-compose.yml", "docker-compose.yaml",
	"compose.yml", "compose.yaml",
}

type ComposeStoreOption struct {
	Type       string          `json:"type,omitempty"`
	Name       string          `json:"name,omitempty"`
	Url        string          `json:"url,omitempty"`
	AppName    string          `json:"appName,omitempty"`
	AppVersion string          `json:"appVersion,omitempty"`
	Runtime    StoreAppRuntime `json:"runtime,omitzero"`
	SyncDone   bool            `json:"syncDone,omitempty"` // 普通商店首次部署成功后才停止同步模板。
}

type ComposeSettingOption struct {
	Status            string              `json:"status,omitempty"`
	Dangling          bool                `json:"dangling"`
	Delegate          *bool               `json:"delegate"` // 配置委托给面板，原 Uri 仍作为同步目标。
	Type              string              `json:"type"`
	Uri               []string            `json:"uri,omitempty"`
	RemoteUrl         string              `json:"remoteUrl,omitempty"`
	Script            *compose.Script     `json:"script,omitempty"`
	Store             *ComposeStoreOption `json:"store,omitempty"`
	Environment       []types.EnvItem     `json:"environment,omitempty"`
	DockerEnvName     string              `json:"dockerEnvName,omitempty"`
	DeployServiceName []string            `json:"deployServiceName,omitempty"`
	CreatedAt         string              `json:"createdAt,omitempty"`
	UpdatedAt         string              `json:"updatedAt,omitempty"`
	Message           string              `json:"message,omitempty"`
	RunName           string              `json:"-"` // Deprecated: 兼容旧版有前缀的名称
}

func (self ComposeSettingOption) IsPlugin() bool {
	return self.Type == ComposeTypeStore && self.Store != nil && self.Store.Name == define.StoreSystemPluginName
}

func (self ComposeSettingOption) IsDelegate() bool {
	return self.Type == ComposeTypeOutPath && self.Delegate != nil && *self.Delegate
}

func (self ComposeSettingOption) GetOverrideFileName(taskName string) string {
	if self.Type == ComposeTypeOutPath && !self.IsDelegate() {
		return fmt.Sprintf(define.ComposeProjectDeployOverrideOutPathFileName, taskName)
	}
	return define.ComposeProjectDeployOverrideFileName
}
