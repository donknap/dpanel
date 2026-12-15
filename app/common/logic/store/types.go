package store

import (
	"context"
	"errors"

	"github.com/donknap/dpanel/common/accessor"
	"github.com/donknap/dpanel/common/service/docker"
)

var ErrUnsupported = errors.New("store operation is not supported")

type SourceOption struct {
	DockerClient *docker.Client
}

type StoreSource interface {
	Check(ctx context.Context) (string, error)
	Sync(ctx context.Context, sourceURL string) ([]accessor.StoreAppDetail, error)
	GetList() ([]accessor.StoreAppDetail, error)
	PreInstall(appName string, version *VersionTemplate) error
}

// VersionTemplate 保留选择的版本名，即使模板内容来自 Ref 指向的版本。
type VersionTemplate struct {
	accessor.StoreAppVersionItem
	VersionName string
}
