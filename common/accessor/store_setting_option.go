package accessor

import (
	"github.com/donknap/dpanel/common/service/docker/types"
)

type StoreAppInstallDetail struct {
	StoreId int32  `json:"storeId" binding:"required,gt=0"`
	AppName string `json:"appName" binding:"required"`
	Version string `json:"version" binding:"required"`
}

type StoreAppDetail struct {
	Local        bool                           `json:"local,omitempty"`
	Title        string                         `json:"title"`
	Titles       map[string]string              `json:"titles,omitempty"`
	Name         string                         `json:"name"`
	Logo         string                         `json:"logo"`
	Content      string                         `json:"content"` // Deprecated: instead Contents["zh"]
	Contents     map[string]string              `json:"contents,omitempty"`
	Description  string                         `json:"description"` // Deprecated: instead Descriptions["zh"]
	Descriptions map[string]string              `json:"descriptions,omitempty"`
	Tag          []string                       `json:"tag"`
	Website      string                         `json:"website"`
	GitHub       string                         `json:"github,omitempty"`
	Document     string                         `json:"document,omitempty"`
	Version      map[string]StoreAppVersionItem `json:"version"`
}

type StoreAppEntryItem struct {
	Name    string            `json:"name,omitempty" yaml:"name"`
	Title   map[string]string `json:"title" yaml:"title"`
	Type    string            `json:"type" yaml:"type"`
	Service string            `json:"service,omitempty" yaml:"-"`
	Url     string            `json:"url" yaml:"entry"`
}

type StoreAppCap struct {
	Name    string   `json:"name" yaml:"name"`
	Service []string `json:"service,omitempty" yaml:"service"`
}

type StoreAppRuntime struct {
	Entry []StoreAppEntryItem `json:"entry,omitempty"`
	Cap   []StoreAppCap       `json:"cap,omitempty"`
}

type StoreAppVersionItem struct {
	StoreAppRuntime `yaml:",inline"`
	Prebuild        bool              `json:"prebuild,omitempty"`
	Name            string            `json:"name"`
	PanelMinVersion string            `json:"panelMinVersion,omitempty"`
	ComposeFile     string            `json:"composeFile" yaml:"composeFile"`
	Environment     []types.EnvItem   `json:"environment,omitempty"`
	Script          map[string]string `json:"script,omitempty"`
	Download        string            `json:"download"`
	Ref             string            `json:"ref"` // 引用某个版本的数据
	Default         bool              `json:"default"`
}

type StoreSettingOption struct {
	// Setting 整体使用 JSON 入库，运行时来源不能参与序列化。
	Mirror    []string         `json:"-"`
	Type      string           `json:"type,omitempty"`
	Url       string           `json:"url,omitempty"`
	Release   string           `json:"release,omitempty"`
	Apps      []StoreAppDetail `json:"apps,omitempty"`
	Total     int              `json:"total"`
	UpdatedAt int64            `json:"updatedAt,omitempty"`
}
