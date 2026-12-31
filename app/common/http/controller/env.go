package controller

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/donknap/dpanel/app/common/logic"
	statLogic "github.com/donknap/dpanel/app/common/logic/stat"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/agent/factor"
	"github.com/donknap/dpanel/common/service/docker"
	types2 "github.com/donknap/dpanel/common/service/docker/types"
	event2 "github.com/donknap/dpanel/common/service/notice"
	"github.com/donknap/dpanel/common/service/ssh"
	"github.com/donknap/dpanel/common/service/storage"
	"github.com/donknap/dpanel/common/service/tunnel"
	sshdriver "github.com/donknap/dpanel/common/service/tunnel/driver/ssh"
	"github.com/donknap/dpanel/common/types/define"
	"github.com/donknap/dpanel/common/types/event"
	"github.com/gin-gonic/gin"
	"github.com/we7coreteam/w7-rangine-go/v2/pkg/support/facade"
	"github.com/we7coreteam/w7-rangine-go/v2/src/http/controller"
)

type Env struct {
	controller.Abstract
}

func (self Env) GetList(http *gin.Context) {
	type ParamsValidate struct {
		EnableCertContent bool `json:"enableCertContent"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}

	var current types2.DockerEnv

	result := make([]*types2.DockerEnv, 0)
	if setting, err := (logic.Setting{}).GetValue(logic.SettingGroupSetting, logic.SettingGroupSettingDocker); err == nil {
		for _, item := range setting.Value.Docker {
			if item.RemoteType == define.DockerRemoteTypeWSL {
				item.ServerUrl = "127.0.0.1"
			}
			if params.EnableCertContent && item.EnableTLS {
				if content, err := os.ReadFile(function.SafePathJoin(storage.Local{}.GetCertPath(), item.TlsCa)); err == nil {
					item.TlsCa = string(content)
				} else {
					item.TlsCa = ""
				}
				if content, err := os.ReadFile(function.SafePathJoin(storage.Local{}.GetCertPath(), item.TlsCert)); err == nil {
					item.TlsCert = string(content)
				} else {
					item.TlsCert = ""
				}
				if content, err := os.ReadFile(function.SafePathJoin(storage.Local{}.GetCertPath(), item.TlsKey)); err == nil {
					item.TlsKey = string(content)
				} else {
					item.TlsKey = ""
				}
			}
			if docker.Sdk.Name == item.Name {
				current = *item
			}
			result = append(result, item)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Name < result[j].Name
	})
	for i, item := range result {
		response := *item
		status := types2.DockerStatus{
			Available: false,
			Message:   "",
		}
		if v, ok := storage.Cache.Get(fmt.Sprintf(storage.CacheKeyDockerStatus, item.Name)); ok {
			status = v.(types2.DockerStatus)
		}
		response.DockerStatus = &status
		response.SshServerInfo, _ = response.SshServerInfo.Decrypt(true)
		response.Tunnel, _ = response.Tunnel.Decrypt(true)
		if response.TlsKey != "" {
			response.TlsKey = function.MaskSensitiveValue(response.TlsKey)
		}
		result[i] = &response
	}
	self.JsonResponseWithoutError(http, gin.H{
		"currentName":  current.Name,
		"currentTitle": current.Title,
		"list":         result,
	})
	return
}

func (self Env) Create(http *gin.Context) {
	type ParamsValidate struct {
		types2.DockerEnv
		Check *bool `json:"check"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}
	if params.RemoteType == define.DockerRemoteTypeWSL {
		distribution := strings.TrimPrefix(params.Address, "wsl://")
		if runtime.GOOS != "windows" || !strings.HasPrefix(params.Address, "wsl://") || distribution == "" || strings.ContainsAny(distribution, "\\/\r\n\x00") || params.EnableTLS || params.EnableSSH || params.DockerType != "docker" {
			self.JsonResponseWithError(http, fmt.Errorf("invalid WSL Docker environment"), 500)
			return
		}
		params.ServerUrl = "127.0.0.1"
	}
	if !function.IsSafeString(params.Name, function.StringRuleName) {
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageSystemEnvNameInvalid), 500)
		return
	}
	if params.EnableTLS && (params.TlsCa == "" || params.TlsCert == "" || params.TlsKey == "") {
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageSystemEnvTlsInvalidCert), 500)
		return
	}
	oldDockerEnv := &types2.DockerEnv{}
	if v, err := (logic.Env{}).GetEnvByName(params.Name); err == nil {
		oldDockerEnv = v
		if function.IsSensitivePlaceholder(params.TlsKey) {
			params.TlsKey = oldDockerEnv.TlsKey
		}
	}
	if err := params.SshServerInfo.Encrypt(oldDockerEnv.SshServerInfo); err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	if err := params.Tunnel.Encrypt(oldDockerEnv.Tunnel); err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	if params.Enable == nil {
		params.Enable = function.Ptr(true)
	}
	check := params.Check == nil || *params.Check

	defaultEnv := params.DockerEnv.IsDefault()

	if params.EnableComposePath {
		if params.ComposePath == "" {
			params.ComposePath = fmt.Sprintf("compose-%s", params.Name)
		}
	}
	composePath := function.SafePathJoin(storage.Local{}.GetStorageLocalPath(), params.ComposePath)
	if relComposePath, err := filepath.Rel(storage.Local{}.GetStorageLocalPath(), composePath); err == nil {
		params.ComposePath = relComposePath
	}
	_ = os.MkdirAll(composePath, 0755)

	dockerEnv := &types2.DockerEnv{
		Name:              params.Name,
		Title:             params.Title,
		Address:           params.Address,
		Default:           defaultEnv,
		ServerUrl:         params.ServerUrl,
		EnableTLS:         params.EnableTLS,
		TlsCa:             params.TlsCa,
		TlsCert:           params.TlsCert,
		TlsKey:            params.TlsKey,
		EnableComposePath: params.EnableComposePath,
		EnableSystemStat:  params.EnableSystemStat,
		ComposePath:       params.ComposePath,
		EnableSSH:         params.EnableSSH,
		SshServerInfo:     params.SshServerInfo,
		Tunnel:            params.Tunnel,
		RemoteType:        params.RemoteType,
		DockerType:        params.DockerType,
		Enable:            params.Enable,
	}

	if params.EnableTLS {
		certList := []struct {
			name    string
			content string
		}{
			{
				name:    "ca.pem",
				content: params.TlsCa,
			},
			{
				name:    "cert.pem",
				content: params.TlsCert,
			},
			{
				name:    "key.pem",
				content: params.TlsKey,
			},
		}
		for _, s := range certList {
			if s.content == "" || !strings.Contains(s.content, "-----BEGIN") {
				continue
			}
			path := function.SafePathJoin(storage.Local{}.GetCertPath(), dockerEnv.CertRoot(), s.name)
			err := os.MkdirAll(filepath.Dir(path), os.ModePerm)
			if err != nil {
				self.JsonResponseWithError(http, err, 500)
				return
			}
			err = os.WriteFile(path, []byte(s.content), 0o600)
			if err != nil {
				self.JsonResponseWithError(http, err, 500)
				return
			}
		}
		dockerEnv.TlsCa = filepath.Join(dockerEnv.CertRoot(), "ca.pem")
		dockerEnv.TlsCert = filepath.Join(dockerEnv.CertRoot(), "cert.pem")
		dockerEnv.TlsKey = filepath.Join(dockerEnv.CertRoot(), "key.pem")
	}

	var dockerClient *docker.Client
	if check {
		knownHostsCallback := ssh.NewDefaultKnownHostCallback()
		if (params.EnableSSH || params.RemoteType == define.DockerRemoteTypeSSH) && params.SshServerInfo != nil && params.SshServerInfo.Address != "" {
			_ = knownHostsCallback.Delete(params.SshServerInfo.Address, params.SshServerInfo.Port)
		}
		if (params.EnableSSH || params.RemoteType == define.DockerRemoteTypeSSH || params.RemoteType == define.DockerRemoteTypeTcp) && params.Tunnel != nil && params.Tunnel.SSH != nil && params.Tunnel.SSH.Address != "" {
			_ = knownHostsCallback.Delete(params.Tunnel.SSH.Address, params.Tunnel.SSH.Port)
		}
		if params.EnableSSH {
			optionList := []ssh.Option{
				ssh.WithServerInfo(params.SshServerInfo),
				ssh.WithConnectContext(http.Request.Context()),
			}
			var t tunnel.Handler
			if params.Tunnel != nil {
				tunnelClient, err := ssh.NewClient(
					ssh.WithServerInfo(params.Tunnel.SSH),
					ssh.WithConnectContext(http.Request.Context()),
				)
				if err != nil {
					self.JsonResponseWithError(http, err, 500)
					return
				}
				t, err = tunnel.New(sshdriver.New(tunnelClient), tunnel.WithDynamicDial())
				if err != nil {
					self.JsonResponseWithError(http, err, 500)
					return
				}
				optionList = append(optionList, ssh.WithDial(t.DialContext))
			}
			sshClient, err := ssh.NewClient(optionList...)
			if err != nil {
				if t != nil {
					_ = t.Close()
				}
				self.JsonResponseWithError(http, err, 500)
				return
			}
			defer func() {
				sshClient.Close()
			}()
		}

		client, err := docker.NewClientWithDockerEnv(dockerEnv)
		if err != nil {
			self.JsonResponseWithError(http, err, 500)
			return
		}
		_, err = client.Client.Info(client.GetTryCtx())
		if err != nil {
			client.Close()
			if function.ErrorHasKeyword(err, "Maximum supported") {
				self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageSystemEnvApiTooOld, "err", err.Error()), 500)
				return
			}
			self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageSystemEnvDockerApiFailed, "error", err.Error()), 500)
			return
		}
		dockerClient = client
	}

	if dockerClient != nil {
		if docker.Sdk.Name == params.Name {
			oldDockerClient := docker.Sdk
			oldDockerClient.Close()
			if err := docker.WithSockProxy()(dockerClient); err != nil {
				restored, restoreErr := docker.NewClientWithDockerEnv(oldDockerClient.DockerEnv, docker.WithSockProxy())
				if restoreErr == nil {
					docker.Sdk = restored
					dockerClient.Close()
				} else {
					docker.Sdk = dockerClient
					logic.Env{}.UpdateEnv(dockerEnv)
					self.JsonResponseWithError(http, fmt.Errorf("start Docker command proxy: %w; restore previous connection: %v", err, restoreErr), 500)
					return
				}
				self.JsonResponseWithError(http, fmt.Errorf("start Docker command proxy: %w", err), 500)
				return
			}
			docker.Sdk = dockerClient
		} else {
			dockerClient.Close()
		}
	}

	logic.Env{}.UpdateEnv(dockerEnv)

	if *dockerEnv.Enable {
		time.AfterFunc(1*time.Second, func() {
			if newDockerEnv, err := (logic.Env{}).GetEnvByName(dockerEnv.Name); err == nil {
				event2.Monitor.Join(newDockerEnv)
				if err := event2.Monitor.JoinKeepAlive(newDockerEnv.Name, "plugin:init", logic.Plugin{}.InitTunnel); err != nil {
					slog.Warn("register plugin tunnel initialization", "env", newDockerEnv.Name, "error", err)
				}
			}
		})
	} else {
		event2.Monitor.Leave(dockerEnv.Name)
	}
	self.JsonSuccessResponse(http)
	return
}

func (self Env) Switch(http *gin.Context) {
	type ParamsValidate struct {
		Name string `json:"name" binding:"required"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}

	dockerEnv, err := logic.Env{}.GetEnvByName(params.Name)
	if err != nil {
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted), 500)
		return
	}
	oldDockerClient := docker.Sdk
	dockerClient, err := docker.NewClientWithDockerEnv(dockerEnv, docker.WithReachabilityCheck())
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	_, err = dockerClient.Client.Info(dockerClient.GetTryCtx())
	if err != nil {
		dockerClient.Close()
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageSystemEnvDockerApiFailed, "error", err.Error()), 500)
		return
	}
	facade.Event.Publish(event.PluginDestroy, event.DockerDaemonPayload{
		DockerEnvName: oldDockerClient.DockerEnv.Name,
	})
	oldDockerClient.Close()
	if err = docker.WithSockProxy()(dockerClient); err != nil {
		restored, restoreErr := docker.NewClientWithDockerEnv(oldDockerClient.DockerEnv, docker.WithSockProxy())
		if restoreErr == nil {
			docker.Sdk = restored
			dockerClient.Close()
		} else {
			docker.Sdk = dockerClient
			self.JsonResponseWithError(http, fmt.Errorf("start Docker command proxy: %w; restore previous connection: %v", err, restoreErr), 500)
			return
		}
		self.JsonResponseWithError(http, fmt.Errorf("start Docker command proxy: %w", err), 500)
		return
	}
	docker.Sdk = dockerClient
	self.JsonSuccessResponse(http)
	return
}

func (self Env) Delete(http *gin.Context) {
	type ParamsValidate struct {
		Name []string `json:"name" binding:"required"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}

	setting, err := logic.Setting{}.GetValue(logic.SettingGroupSetting, logic.SettingGroupSettingDocker)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}

	for _, name := range params.Name {
		if row, ok := setting.Value.Docker[name]; !ok {
			self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted), 500)
			return
		} else {
			if docker.Sdk.DockerEnv.Name == row.Name {
				self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageSystemEnvCurrentCanNotDelete), 500)
				return
			}
			delete(setting.Value.Docker, name)

			event2.Monitor.Leave(name)

			facade.GetEvent().Publish(event.EnvDeleteEvent, event.EnvPayload{
				Name: name,
				Ctx:  http,
			})
		}
	}
	_ = logic.Setting{}.Save(setting)

	self.JsonSuccessResponse(http)
	return
}

func (self Env) GetDetail(http *gin.Context) {
	type ParamsValidate struct {
		Name string `json:"name"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}
	if params.Name == "" {
		params.Name = docker.Sdk.Name
	}

	dockerEnv, err := logic.Env{}.GetEnvByName(params.Name)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	if dockerEnv.RemoteType == define.DockerRemoteTypeWSL {
		dockerEnv.ServerUrl = "127.0.0.1"
	}
	if dockerEnv.EnableSystemStat {
		dockerSdk := docker.Sdk
		if dockerEnv.Name != docker.Sdk.Name {
			dockerSdk, err = docker.NewClientWithDockerEnv(dockerEnv, docker.WithReachabilityCheck())
			if err == nil {
				defer dockerSdk.Close()
			}
		}
		if err == nil {
			if err = (statLogic.Stat{}).ReconcileSystemStat(dockerSdk); err == nil {
				dockerEnv.EnableSystemStat = dockerSdk.DockerEnv.EnableSystemStat
			}
		}
	}
	if dockerEnv.ServerUrl == "" {
		if d, err := url.Parse(dockerEnv.Address); err == nil {
			if d.Host == "" && d.Scheme == "" {
				dockerEnv.ServerUrl = d.Path
			} else if b, _, exists := strings.Cut(d.Host, ":"); d.Host != "" && exists {
				dockerEnv.ServerUrl = b
			}
		}
	}
	if dockerEnv.EnableSSH && !dockerEnv.IsDefault() && dockerEnv.ServerUrl == "" {
		dockerEnv.ServerUrl = dockerEnv.SshServerInfo.Address
	}
	if dockerEnv.ServerUrl == "" {
		dockerEnv.ServerUrl = "127.0.0.1"
	}
	response := *dockerEnv
	response.SshServerInfo, _ = response.SshServerInfo.Decrypt(true)
	response.Tunnel, _ = response.Tunnel.Decrypt(true)
	self.JsonResponseWithoutError(http, &response)
	return
}

func (self Env) SystemStat(http *gin.Context) {
	type ParamsValidate struct {
		Enable bool `json:"enable"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}

	dockerSdk, err := docker.NewClientWithUser(http)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	dockerEnv, err := (logic.Env{}).GetEnvByName(dockerSdk.Name)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	if params.Enable {
		_, err = factor.NewMonitor(dockerSdk, factor.MonitorCreateOption{})
	} else {
		err = factor.Destroy(dockerSdk, factor.MonitorName)
	}
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	dockerEnv.EnableSystemStat = params.Enable
	logic.Env{}.UpdateEnv(dockerEnv)
	dockerSdk.DockerEnv.EnableSystemStat = params.Enable
	self.JsonSuccessResponse(http)
}
