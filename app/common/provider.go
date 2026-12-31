package common

import (
	"log/slog"
	"net/http"
	"os"

	"github.com/donknap/dpanel/app/common/events"
	"github.com/donknap/dpanel/app/common/http/controller"
	"github.com/donknap/dpanel/app/common/logic"
	"github.com/donknap/dpanel/common/accessor"
	"github.com/donknap/dpanel/common/dao"
	"github.com/donknap/dpanel/common/function"
	common "github.com/donknap/dpanel/common/middleware"
	"github.com/donknap/dpanel/common/service/crontab"
	types2 "github.com/donknap/dpanel/common/service/docker/types"
	"github.com/donknap/dpanel/common/service/family"
	"github.com/donknap/dpanel/common/service/notice"
	"github.com/donknap/dpanel/common/types"
	"github.com/donknap/dpanel/common/types/event"
	"github.com/gin-gonic/gin"
	"github.com/we7coreteam/w7-rangine-go/v2/pkg/support/facade"
	"github.com/we7coreteam/w7-rangine-go/v2/src/http/middleware"
	httpserver "github.com/we7coreteam/w7-rangine-go/v2/src/http/server"
)

type Provider struct {
}

func (provider *Provider) Register(httpServer *httpserver.Server) {
	httpServer.RegisterRouters(func(engine *gin.Engine) {
		// 登录方式列表公开，授权和令牌兑换自行验证凭证，均不依赖面板会话或安全入口 Cookie。
		oauthGroup := engine.Group(function.RouterRootApi())
		oauthGroup.Handlers = gin.HandlersChain{middleware.GetPanicHandlerMiddleware()}
		oauthGroup.POST("/common/user/oauth/providers", common.CorsMiddleware{}.Process, controller.Oauth{}.ProviderList)
		oauthGroup.GET("/common/user/oauth/authorize", common.CorsMiddleware{}.Process, controller.Oauth{}.Authorize)
		oauthGroup.POST("/common/user/oauth/token", controller.Oauth{}.Token)

		cors := engine.Group(function.RouterRootApi(), common.CorsMiddleware{}.Process)

		cors.POST("/common/attach/upload", controller.Attach{}.Upload)
		cors.POST("/common/attach/delete", controller.Attach{}.Delete)
		cors.GET("/common/attach/download", controller.Attach{}.Download)

		// 仓库相关
		cors.POST("/common/registry/create", controller.Registry{}.Create)
		cors.POST("/common/registry/get-list", controller.Registry{}.GetList)
		cors.POST("/common/registry/get-detail", controller.Registry{}.GetDetail)
		cors.POST("/common/registry/delete", controller.Registry{}.Delete)

		// 全局
		cors.POST("/common/log/get-list", controller.Log{}.GetList)
		cors.POST("/common/log/download", controller.Log{}.Download)
		cors.POST("/common/log/prune", controller.Log{}.Prune)

		cors.POST("/common/notice/unread", controller.Notice{}.Unread)
		cors.POST("/common/notice/get-list", controller.Notice{}.GetList)
		cors.POST("/common/notice/delete", controller.Notice{}.Delete)

		// 用户
		feature := new(family.Provider).Feature()
		if !function.InArrayArray(feature, types.FeatureFamilyXk) {
			cors.POST("/common/user/login", controller.User{}.Login)
			cors.POST("/common/user/oauth/callback", controller.User{}.OauthCallback)
		}
		cors.POST("/common/user/create-founder", controller.User{}.CreateFounder)
		cors.POST("/common/user/login-info", controller.User{}.LoginInfo)
		cors.POST("/common/user/get-user-info", controller.User{}.GetUserInfo)

		// 配置
		cors.POST("/common/setting/founder", controller.Setting{}.Founder)
		cors.POST("/common/setting/get-setting", controller.Setting{}.GetSetting)
		cors.POST("/common/setting/get-login-setting", controller.Setting{}.GetLoginSetting)
		cors.POST("/common/setting/save-config", controller.Setting{}.SaveConfig)
		cors.POST("/common/setting/delete", controller.Setting{}.Delete)
		cors.POST("/common/setting/notification-email-test", controller.Home{}.NotificationEmailTest)
		cors.POST("/common/setting/cache", controller.Home{}.Cache)
		cors.POST("/common/setting/notification", controller.Home{}.Notification)

		cors.POST("/common/home/info", controller.Home{}.Info)
		cors.POST("/common/home/consolelink", controller.Home{}.ConsoleLink)

		cors.POST("/common/home/usage", controller.Home{}.Usage)
		cors.POST("/common/home/get-stat-list", controller.Home{}.GetStatList)
		cors.POST("/common/home/reset", controller.Home{}.Reset)

		// 环境管理
		cors.POST("/common/env/get-list", controller.Env{}.GetList)
		cors.POST("/common/env/create", controller.Env{}.Create)
		cors.POST("/common/env/switch", controller.Env{}.Switch)
		cors.POST("/common/env/delete", controller.Env{}.Delete)
		cors.POST("/common/env/get-detail", controller.Env{}.GetDetail)
		cors.POST("/common/env/system-stat", controller.Env{}.SystemStat)

		// 应用商店
		cors.POST("/common/store/create", controller.Store{}.Create)
		cors.POST("/common/store/get-list", controller.Store{}.GetList)
		cors.POST("/common/store/get-app-detail", controller.Store{}.GetAppDetail)
		cors.POST("/common/store/delete", controller.Store{}.Delete)
		cors.POST("/common/store/sync", controller.Store{}.Sync)
		cors.POST("/common/store/check-update", controller.Store{}.CheckUpdate)
		cors.POST("/common/store/deploy", controller.Store{}.Deploy)

		cors.POST("/common/plugin/get-list", controller.Plugin{}.GetList)
		cors.POST("/common/plugin/upload", controller.Plugin{}.Upload)
		cors.POST("/common/plugin/delete", controller.Plugin{}.Delete)
		cors.POST("/common/plugin/prepare", controller.Plugin{}.Prepare)
		cors.POST("/common/plugin/get-credential-list", controller.Plugin{}.GetCredentialList)
		cors.POST("/common/plugin/create-credential", controller.Plugin{}.CreateCredential)
		cors.POST("/common/plugin/delete-credential", controller.Plugin{}.DeleteCredential)
		engine.Any(function.RouterPluginProxy(), controller.Plugin{}.Proxy)

		engine.StaticFS("/dpanel/static/store/file", http.FS(logic.StoreLogoFileSystem{}))

		// 计划任务
		cors.POST("/common/cron/create", controller.Cron{}.Create)
		cors.POST("/common/cron/get-list", controller.Cron{}.GetList)
		cors.POST("/common/cron/get-detail", controller.Cron{}.GetDetail)
		cors.POST("/common/cron/delete", controller.Cron{}.Delete)
		cors.POST("/common/cron/run-once", controller.Cron{}.RunOnce)
		cors.POST("/common/cron/get-log-list", controller.Cron{}.GetLogList)
		cors.POST("/common/cron/prune-log", controller.Cron{}.PruneLog)
		cors.POST("/common/cron/template", controller.Cron{}.Template)

		// 标签及分组
		cors.POST("/common/tag/create", controller.Tag{}.Create)
		cors.POST("/common/tag/get-list", controller.Tag{}.GetList)
		cors.POST("/common/tag/delete", controller.Tag{}.Delete)

		// 文件相关
		cors.POST("/common/explorer/get-path-list", controller.Explorer{}.GetPathList)
		cors.POST("/common/explorer/search-path-list", controller.Explorer{}.SearchPathList)
		cors.POST("/common/explorer/get-path-size", controller.Explorer{}.GetPathSize)
		cors.POST("/common/explorer/get-user-list", controller.Explorer{}.GetUserList)
		cors.POST("/common/explorer/get-content", controller.Explorer{}.GetContent)
		cors.POST("/common/explorer/get-file-stat", controller.Explorer{}.GetFileStat)
		cors.POST("/common/explorer/import", controller.Explorer{}.Import)
		cors.POST("/common/explorer/export", controller.Explorer{}.Export)
		cors.POST("/common/explorer/import-file-content", controller.Explorer{}.ImportFileContent)
		cors.POST("/common/explorer/unzip", controller.Explorer{}.Unzip)
		cors.POST("/common/explorer/archive", controller.Explorer{}.Archive)
		cors.POST("/common/explorer/delete", controller.Explorer{}.Delete)
		cors.POST("/common/explorer/permission", controller.Explorer{}.Permission)
		cors.POST("/common/explorer/mkdir", controller.Explorer{}.MkDir)
		cors.POST("/common/explorer/copy", controller.Explorer{}.Copy)
		cors.POST("/common/explorer/destroy-proxy-container", controller.Explorer{}.DestroyProxyContainer)

		cors.POST("/common/panel/usage", controller.Panel{}.Usage)
		cors.POST("/common/panel/backup", controller.Panel{}.Backup)
		cors.POST("/common/panel/proxy", controller.Panel{}.Proxy)
		cors.POST("/common/panel/update", controller.Panel{}.Update)
		cors.POST("/common/panel/backup-list", controller.Panel{}.BackupList)
		cors.POST("/common/panel/backup-delete", controller.Panel{}.BackupDelete)
		cors.POST("/common/panel/backup-download", controller.Panel{}.BackupDownload)
		cors.POST("/common/panel/backup-restore", controller.Panel{}.BackupRestore)
		cors.POST("/common/panel/backup-import", controller.Panel{}.BackupImport)
		cors.POST("/common/panel/check-new-version", controller.Panel{}.CheckNewVersion)
	})

	httpServer.RegisterRouters(func(engine *gin.Engine) {
		wsCors := engine.Group(function.RouterRootWs(), common.CorsMiddleware{}.Process)

		wsCors.GET("/common/notice", controller.Home{}.WsNotice)
		wsCors.GET("/common/console/container/:id", controller.Home{}.WsContainerConsole)
		wsCors.GET("/common/console/ssh/:name", controller.Home{}.WsSshConsole)
		wsCors.GET("/common/console/shell", controller.Home{}.WsShellConsole)
	})

	_ = facade.GetEvent().Subscribe(event.DockerDaemonEvent, events.Docker{}.Daemon)
	_ = facade.GetEvent().Subscribe(event.DockerMessageEvent, events.Docker{}.Message)

	_ = facade.Event.Subscribe(event.PluginDestroy, events.Plugin{}.Destroy)
	_ = facade.Event.SubscribeAsync(event.AppBootstrap, events.App{}.Bootstrap, false)
	_ = facade.Event.Subscribe(event.AppShutdown, events.App{}.Shutdown)
	// 启动时，初始化计划任务
	crontab.Client.Start()

	if cronList, err := dao.Cron.Order(dao.Cron.ID.Desc()).Find(); err == nil {
		for _, task := range cronList {
			if task.Setting == nil {
				slog.Warn("init crontab task error", "taskID", task.ID, "error", "task setting is empty")
				continue
			}
			if task.Setting.Disable && task.Setting.TriggerType != accessor.CronTriggerTypeManual {
				continue
			}
			if err := (logic.Cron{}).AddCronJob(task); err != nil {
				slog.Warn("init crontab task error", "taskID", task.ID, "name", (logic.Cron{}).GetJobName(task), "error", err)
			}
		}
	}

	// 配置代理
	// TODO: 当前启动恢复依赖 Proxy 主开关，后续再补仅持久化 NO_PROXY 的恢复逻辑。
	if v := (logic.Setting{}).GetDPanelInfo(); v.Proxy != "" {
		_ = os.Setenv("HTTP_PROXY", v.Proxy)
		_ = os.Setenv("http_proxy", v.Proxy)
		_ = os.Setenv("HTTPS_PROXY", v.Proxy)
		_ = os.Setenv("https_proxy", v.Proxy)
		_ = os.Setenv("NO_PROXY", v.NoProxy)
		_ = os.Setenv("no_proxy", v.NoProxy)
		slog.Info("dpanel set proxy", "url", v.Proxy)
	}

	// 启动全局的监控
	dockerEnvList := make(map[string]*types2.DockerEnv)
	logic.Setting{}.GetByKey(logic.SettingGroupSetting, logic.SettingGroupSettingDocker, &dockerEnvList)
	for _, env := range dockerEnvList {
		if env.Enable != nil && !*env.Enable {
			continue
		}
		notice.Monitor.Join(env)
		if err := notice.Monitor.JoinKeepAlive(env.Name, "plugin:init", logic.Plugin{}.InitTunnel); err != nil {
			slog.Warn("register plugin tunnel initialization", "env", env.Name, "error", err)
		}
	}
	facade.Event.Publish(event.AppBootstrap, event.AppBootstrapPayload{
		DockerEnvList: dockerEnvList,
	})
}
