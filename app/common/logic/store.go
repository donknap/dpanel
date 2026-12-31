package logic

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/donknap/dpanel/app/common/logic/store"
	"github.com/donknap/dpanel/common/accessor"
	"github.com/donknap/dpanel/common/dao"
	"github.com/donknap/dpanel/common/entity"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/storage"
	"github.com/donknap/dpanel/common/types/define"
	"golang.org/x/mod/semver"
)

type Store struct{ row *entity.Store }

type StoreApp struct {
	accessor.StoreAppDetail
	Source *entity.Store
}

type StoreAppVersion struct {
	store.VersionTemplate
	App *StoreApp
}

func (Store) NewByID(id int32) (*Store, error) {
	row, err := dao.Store.Where(dao.Store.ID.Eq(id)).First()
	if err != nil {
		return nil, err
	}
	return &Store{row: row}, nil
}

func (Store) NewByName(name string) (*Store, error) {
	row, err := dao.Store.Where(dao.Store.Name.Eq(name)).First()
	if err != nil {
		return nil, err
	}
	return &Store{row: row}, nil
}

func (self *Store) GetApp(name string) (*StoreApp, error) {
	if self.row.Setting == nil || !function.IsSafeString(self.row.Name, function.StringRuleName) || !function.IsSafeString(name, function.StringRuleName) {
		return nil, os.ErrPermission
	}
	app, _, ok := function.PluckArrayItemWalk(self.row.Setting.Apps, func(item accessor.StoreAppDetail) bool { return item.Name == name })
	if !ok {
		return nil, function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted)
	}
	return &StoreApp{StoreAppDetail: app, Source: self.row}, nil
}

func (app *StoreApp) GetVersion(name string) (*StoreAppVersion, error) {
	if name == "" {
		// 插件源只发布当前版本，版本名不一定是语义化版本号。
		var latest string
		for key := range app.Version {
			if len(app.Version) == 1 || key == "latest" {
				name = key
				break
			}
			value := "v" + strings.TrimPrefix(key, "v")
			if !semver.IsValid(value) {
				continue
			}
			if order := semver.Compare(value, latest); order > 0 || order == 0 && key < name {
				name, latest = key, value
			}
		}
	}
	version, ok := app.Version[name]
	if name == "" || !ok {
		return nil, function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted)
	}
	for count := 0; version.Ref != ""; count++ {
		if count >= len(app.Version) {
			return nil, function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted)
		}
		version, ok = app.Version[version.Ref]
		if !ok {
			return nil, function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted)
		}
	}
	relPath, err := filepath.Rel(app.Source.Name, function.SlashPathToSystem(version.ComposeFile))
	if err != nil || !filepath.IsLocal(relPath) || relPath == "." {
		return nil, os.ErrPermission
	}
	template := store.VersionTemplate{StoreAppVersionItem: version, VersionName: name}
	template.SetSourceEnvironment(app.Source.Setting.Type, app.Name)
	return &StoreAppVersion{App: app, VersionTemplate: template}, nil
}

type StoreLogoFileSystem struct {
	fs.FS
}

func (self StoreLogoFileSystem) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, fs.ErrNotExist
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".md", ".png":
	default:
		return nil, fs.ErrNotExist
	}

	root, err := os.OpenRoot(storage.Local{}.GetStorePath())
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = root.Close()
	}()

	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fs.ErrNotExist
	}
	return root.Open(name)
}
