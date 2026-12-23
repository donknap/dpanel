package main

import (
	"bytes"
	"crypto/rand"
	"embed"
	_ "embed"
	"fmt"
	"io/fs"
	"log/slog"
	http2 "net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/docker/docker/client"
	"github.com/donknap/dpanel/app/application"
	"github.com/donknap/dpanel/app/common"
	"github.com/donknap/dpanel/app/common/http/controller"
	"github.com/donknap/dpanel/app/common/logic"
	"github.com/donknap/dpanel/app/ctrl"
	"github.com/donknap/dpanel/app/socket"
	"github.com/donknap/dpanel/common/accessor"
	"github.com/donknap/dpanel/common/dao"
	"github.com/donknap/dpanel/common/entity"
	"github.com/donknap/dpanel/common/function"
	common2 "github.com/donknap/dpanel/common/middleware"
	"github.com/donknap/dpanel/common/migrate"
	"github.com/donknap/dpanel/common/service/docker"
	"github.com/donknap/dpanel/common/service/docker/types"
	"github.com/donknap/dpanel/common/service/exec/local"
	"github.com/donknap/dpanel/common/service/family"
	"github.com/donknap/dpanel/common/service/fs/staticfs"
	"github.com/donknap/dpanel/common/service/storage"
	"github.com/donknap/dpanel/common/types/define"
	"github.com/donknap/dpanel/common/types/event"
	"github.com/gin-contrib/gzip"
	"github.com/gin-gonic/gin"
	"github.com/patrickmn/go-cache"
	"github.com/spf13/viper"
	"github.com/we7coreteam/w7-rangine-go/v2/pkg/support/facade"
	app "github.com/we7coreteam/w7-rangine-go/v2/src"
	"github.com/we7coreteam/w7-rangine-go/v2/src/core/helper"
	"github.com/we7coreteam/w7-rangine-go/v2/src/http"
	"github.com/we7coreteam/w7-rangine-go/v2/src/http/middleware"
)

var (
	//go:embed config.yaml
	ConfigFile []byte
	//go:embed asset
	Asset embed.FS

	stopSignal chan os.Signal
	exitCode   int
)

var DPanelVersion string
var DPanelRelease string

func main() {
	storagePath := os.Getenv("DP_SYSTEM_STORAGE_LOCAL_PATH")
	// 兼容旧变量；同时配置时以旧变量为准。
	if v := os.Getenv("STORAGE_LOCAL_PATH"); v != "" {
		storagePath = v
	}
	if storagePath == "" {
		// 兼容没有配置存储目录的情况
		exePath, _ := os.Executable()
		storagePath = filepath.Dir(exePath)
	}
	if err := os.Setenv("DP_SYSTEM_STORAGE_LOCAL_PATH", storagePath); err != nil {
		panic(err)
	}

	storagePathStat, err := os.Stat(storagePath)
	if err == nil && !storagePathStat.IsDir() {
		panic(fmt.Sprintf("%s must be a directory", storagePathStat.Name()))
	}
	if err != nil {
		_ = os.MkdirAll(storagePath, os.ModePerm)
	}

	myApp := app.NewApp(
		app.Option{
			Name:    "w7-rangine-go-skeleton",
			Version: DPanelVersion,
			DefaultConfigLoader: func(config *viper.Viper) {
				config.SetConfigType("yaml")
				err := config.MergeConfig(bytes.NewReader(helper.ParseConfigContentEnv(ConfigFile)))
				if err != nil {
					panic(err)
				}
			},
		},
	)
	if DPanelVersion == "" {
		DPanelVersion = facade.GetConfig().GetString("app.version")
	} else {
		facade.GetConfig().Set("app.version", DPanelVersion)
	}
	facade.GetConfig().Set("app.release", DPanelRelease)
	initHomeDir()

	// 注册数据库
	db, err := facade.GetDbFactory().Channel("default")
	if err != nil {
		panic(err)
	}
	db.Logger = function.SQLLogger{Interface: db.Logger}
	dao.SetDefault(db)

	// 注册资源
	storage.Cache.Set(storage.CacheKeyAsset, Asset, cache.DefaultExpiration)

	if isAppServer() {
		// os.Exit 不执行剩余的 defer，先注册退出，让后续的资源清理先执行。
		defer func() {
			if exitCode != 0 {
				os.Exit(exitCode)
			}
		}()

		slog.Warn(define.PanelBanner)
		slog.Info("config", "env", facade.GetConfig().GetString("app.env"), "version", DPanelVersion, "date", time.Now())
		slog.Info("config", "storage", storage.Local{}.GetStorageLocalPath())
		slog.Debug("system", "env", os.Environ())

		err = initDb()
		if err != nil {
			panic(err)
		}
		err = initPath()
		if err != nil {
			panic(err)
		}
		err = initRSA()
		if err != nil {
			panic(err)
		}
		// DP_RUN_IN_CONTAINER 也用于本地模拟，不应因此在宿主机写标记。
		if _, err := os.Stat("/.dockerenv"); err == nil {
			token := rand.Text()
			if err = os.MkdirAll(filepath.Dir(define.PanelContainerEnvPath), 0700); err == nil {
				err = os.WriteFile(define.PanelContainerEnvPath, []byte("token="+token+"\n"), 0600)
			}
			if err != nil {
				slog.Warn("write dpanel container marker", "error", err)
			} else {
				storage.Cache.Set(define.PanelContainerEnvPath, token, cache.NoExpiration)
				defer os.Remove(define.PanelContainerEnvPath)
			}
		}
		err = initDocker()
		if err != nil {
			panic(err)
		}

		if isDebug() {
			storage.Cache.Set(storage.CacheKeyCommonServerStartTime, time.Date(2024, 6, 5, 0, 0, 0, 0, time.UTC), cache.DefaultExpiration)
		} else {
			storage.Cache.Set(storage.CacheKeyCommonServerStartTime, time.Now(), cache.DefaultExpiration)
		}

		if v, err := Asset.ReadDir("asset/static/i18n"); err == nil && !isDebug() {
			storage.Cache.Set(storage.CacheKeySettingLocale, function.PluckArrayWalk(v, func(item fs.DirEntry) (string, bool) {
				return strings.TrimSuffix(item.Name(), filepath.Ext(item.Name())), true
			}), cache.DefaultExpiration)
		}

		// 业务中需要使用 http server，这里需要先实例化
		httpServer := new(http.Provider).Register(myApp.GetConfig(), myApp.GetConsole(), myApp.GetServerManager()).Export()
		// 注册一些全局中间件，路由或是其它一些全局操作
		httpServer.Use(common2.DebugMiddleware{}.Process, middleware.GetPanicHandlerMiddleware())
		// 注册 family 中间件
		if v := (family.Provider{}).Middleware(); v != nil {
			httpServer.Use(v...)
		}
		httpServer.Use(common2.AuthMiddleware{}.Process, common2.EntranceMiddleware{}.Process, common2.CacheMiddleware{}.Process)
		httpServer.RegisterRouters(
			func(engine *gin.Engine) {
				subFs, _ := fs.Sub(Asset, "asset/static")
				gzipMiddleware := engine.Use(gzip.Gzip(gzip.DefaultCompression, gzip.WithExcludedPaths([]string{function.RouterRootPlugin()})))
				gzipMiddleware.StaticFS(function.RouterUri("/dpanel/static/asset"), staticfs.NewStaticFs(subFs))

				engine.StaticFileFS(function.RouterUri("/favicon.ico"), "/img/dpanel.ico", http2.FS(subFs))
				engine.Static(function.RouterUri("/dpanel/static/image"), filepath.Join(storage.Local{}.GetSaveRootPath(), "image"))

				engine.NoRoute(func(http *gin.Context) {
					http.Set("asset", Asset)
					controller.Home{}.Index(http)
					return
				})
			},
		)

		new(family.Provider).Register(httpServer)
		new(common.Provider).Register(httpServer)
		new(application.Provider).Register(httpServer)
		new(socket.Provider).Register(httpServer.Engine)
	}

	new(ctrl.Provider).Command(facade.GetConsole())
	if isAppServer() {
		// 框架收到停止信号后直接返回，不提供信号类型。
		stopSignal = make(chan os.Signal, 1)
		signal.Notify(stopSignal, syscall.SIGINT, syscall.SIGTERM)
	}
	myApp.RunConsole()
	if isAppServer() {
		facade.Event.Publish(event.AppShutdown)
		signal.Stop(stopSignal)
		select {
		case sig := <-stopSignal:
			exitCode = 128 + int(sig.(syscall.Signal))
		default:
		}
	}
}

func isAppServer() bool {
	return function.InArray(os.Args, "server:start")
}

func isDebug() bool {
	return facade.GetConfig().GetString("app.env") == "debug"
}

func initHomeDir() {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		homeDir = storage.Local{}.GetStorageLocalPath()
		if err = os.Setenv("HOME", homeDir); err != nil {
			slog.Warn("main set home dir", "path", homeDir, "error", err)
			return
		}
		slog.Debug("main set home dir", "path", homeDir)
	}

	sshDir := filepath.Join(homeDir, ".ssh")
	if err := os.MkdirAll(sshDir, 0700); err != nil {
		slog.Warn("main create ssh dir", "path", sshDir, "error", err)
	}
}

func initDb() error {
	if isDebug() {
		return nil
	}
	db, err := facade.GetDbFactory().Channel("default")
	if err != nil {
		return err
	}
	// 同步数据库
	err = db.Migrator().AutoMigrate(
		&entity.Backup{},
		&entity.Compose{},
		&entity.Cron{},
		&entity.CronLog{},
		&entity.Image{},
		&entity.Notice{},
		&entity.Registry{},
		&entity.Setting{},
		&entity.Site{},
		&entity.SiteDomain{},
		&entity.SiteUpgrade{},
		&entity.Store{},
		&entity.UserPermission{},
	)
	if err != nil {
		return err
	}
	migrateTableData := []migrate.Updater{
		// 旧迁移会整行保存 Compose，先转换历史商店来源。
		&migrate.Upgrade20261209{},
		&migrate.Upgrade20240909{},
		&migrate.Upgrade20250113{},
		&migrate.Upgrade20250401{},
		&migrate.Upgrade20250521{},
		&migrate.Upgrade20261011{},
		&migrate.Upgrade20261030{},
	}
	for _, updater := range migrateTableData {
		slog.Info("main", "migrate", updater.Version())
		err = updater.Upgrade()
		if err != nil {
			slog.Warn("main", "migrate", err)
		}
	}

	registryRow, _ := dao.Registry.Where(dao.Registry.ServerAddress.Eq("docker.io")).First()
	if registryRow == nil {
		_ = dao.Registry.Create(&entity.Registry{
			Title:         "Docker Hub",
			ServerAddress: "docker.io",
			Setting: &accessor.RegistrySettingOption{
				Username: "anonymous",
				Proxy:    []string{},
			},
		})
	}
	return nil
}

func initPath() error {
	runEnvType := facade.GetConfig().GetString("app.env")
	if runEnvType == "debug" {
		return nil
	}
	// 初始化挂载目录
	initPathList := []string{
		"acme",
		"backup",
		"cert",
		"cert/rsa",
		"cert/docker",
		"compose",
		"nginx/extra_host",
		"nginx/proxy_host",
		"nginx/temp",
		"script",
		"storage",
		"store",
		"logs",
		"sock",
		"buildx",
	}
	for _, path := range initPathList {
		realPath := storage.Local{}.GetStorageLocalPath() + "/" + path
		if _, err := os.Lstat(realPath); err != nil {
			err = os.MkdirAll(realPath, os.ModePerm)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func initRSA() error {
	// 用户可以自行配置证书的位置，如果没有则自动生成
	// 证书用于 jwt 签名及其它密码加密
	rsaIdFiles := []string{
		facade.GetConfig().GetString("system.rsa.pub"),
		facade.GetConfig().GetString("system.rsa.key"),
	}

	if !function.FileExists(rsaIdFiles...) {
		for _, file := range rsaIdFiles {
			_ = os.Remove(file)
		}
		_, err := local.QuickRun("ssh-keygen",
			"-t", "rsa",
			"-b", "4096",
			"-f", rsaIdFiles[1],
			"-N", "",
			"-C", define.PanelAuthor+"@"+define.PanelWebSite)
		if err != nil {
			return err
		}
	}

	contents := function.PluckArrayWalk(rsaIdFiles, func(p string) ([]byte, bool) {
		c, err := os.ReadFile(p)
		return c, err == nil
	})

	// 将 rsa 加载内存中，方便使用
	storage.Cache.Set(storage.CacheKeyRsaPub, contents[0], cache.DefaultExpiration)
	storage.Cache.Set(storage.CacheKeyRsaKey, contents[1], cache.DefaultExpiration)

	return nil
}

func initDocker() error {
	// 当前如果有连接，则添加一条docker环境数据
	defaultDockerHost := client.DefaultDockerHost
	if e := os.Getenv(client.EnvOverrideHost); e != "" {
		defaultDockerHost = e
	}
	var defaultDockerEnv *types.DockerEnv
	if v, err := (logic.Env{}).GetDefaultEnv(); err == nil && v != nil {
		defaultDockerEnv = v
	} else {
		remoteType := define.DockerRemoteTypeSock
		if strings.HasPrefix(defaultDockerHost, "tcp://") {
			remoteType = define.DockerRemoteTypeTcp
		}
		defaultDockerEnv = &types.DockerEnv{
			Name:       define.DockerDefaultClientName,
			Title:      define.DockerDefaultClientName,
			Address:    defaultDockerHost,
			Default:    true,
			RemoteType: remoteType,
		}
		logic.Env{}.UpdateEnv(defaultDockerEnv)
	}
	// 初始化一个 sdk 连接，只是为了防止报错，里面不包含实际的 docker client，真实的连接在后续协程或是切换中处理
	docker.Sdk = docker.NewEmptyClient(defaultDockerEnv)
	if defaultDockerEnv.Enable != nil && !*defaultDockerEnv.Enable {
		return nil
	}
	go func() {
		// 改为异步连接后，如果用户在连接期间切换到其它服务端。如果在连接期间用户主动切换了连接，这里就不再赋值了
		if dockerClient, err := docker.NewClientWithDockerEnv(defaultDockerEnv, docker.WithReachabilityCheck(), docker.WithSockProxy()); err == nil {
			if _, err = dockerClient.Client.Info(dockerClient.GetTryCtx()); err == nil && docker.Sdk.Name == dockerClient.Name {
				docker.Sdk = dockerClient
			} else {
				dockerClient.Close()
			}
		} else {
			slog.Warn("init docker", "name", defaultDockerEnv.Name, "remoteType", defaultDockerEnv.RemoteType, "tlsEnabled", defaultDockerEnv.EnableTLS, "errorType", fmt.Sprintf("%T", err))
		}
	}()
	return nil
}
