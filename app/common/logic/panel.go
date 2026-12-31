package logic

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"text/template"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/errdefs"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/docker"
	"github.com/donknap/dpanel/common/service/docker/types"
	"github.com/donknap/dpanel/common/service/storage"
	types2 "github.com/donknap/dpanel/common/types"
	"github.com/donknap/dpanel/common/types/define"
)

type Panel struct {
}

var panelUpdateAllowedArgKeys = []string{
	"version",
	"edition",
	"dev",
	"release",
	"proxy",
	"base-url",
	"log-level",
	"backup",
	"base-image",
	"dns",
	"network-mode",
}

// 容器内触发升级时必须以 detached 模式运行 installer，避免当前进程/容器退出后升级中断。
const panelUpdateCommandTemplate = `
{{- if eq .type "container" -}}
docker run -d --rm --pull always -v {{ shellSafe .dockerSockHost }}:/var/run/docker.sock{{- range .mounts }} -v {{ shellSafe .host }}:{{ shellSafe .dest }}{{- end }} {{ .installerDownloadSource }} upgrade -y --log-path {{ shellSafe .installerLogPath }} --name {{ shellSafe .name }}{{- range $key, $value := .params }}{{- $arg := shellSafe $value }}{{- if ne $arg "" }} --{{ $key }} {{ $arg }}{{- end }}{{- end }}
{{- else -}}
curl -sSL https://dpanel.cc/quick.sh | bash -s -- upgrade -y -d --log-path {{ shellSafe .installerLogPath }} --name {{ shellSafe .name }}{{- range $key, $value := .params }}{{- $arg := shellSafe $value }}{{- if ne $arg "" }} --{{ $key }} {{ $arg }}{{- end }}{{- end }}
{{- end }}`

func (self Panel) GetPanelPath() []*types.ValueItem {
	savePath := []*types.ValueItem{
		{Name: "database", Value: "./dpanel.db"},
		{Name: "acme", Value: "./acme"},
		{Name: "backup", Value: "./backup"},
		{Name: "cert", Value: "./cert"},
		{Name: "compose-local", Value: "./compose"},
		{Name: "nginx", Value: "./nginx"},
		{Name: "script", Value: "./script"},
		{Name: "export/file", Value: "./storage/export/file"},
		{Name: "export/container", Value: "./storage/export/container"},
		{Name: "export/image", Value: "./storage/export/image"},
		{Name: "temp", Value: "./storage/temp"},
		{Name: "image", Value: "./storage/image"},
		{Name: "store", Value: "./store"},
		{Name: "lic", Value: "./dpanel.lic"},
	}

	if setting, err := (Setting{}).GetValue(SettingGroupSetting, SettingGroupSettingDocker); err == nil {
		for _, item := range setting.Value.Docker {
			if item.EnableComposePath {
				name := fmt.Sprintf("compose-%s", item.Name)
				savePath = append(savePath, &types.ValueItem{
					Name:  name,
					Value: name,
				})
			}
		}
	}

	return savePath
}

func (self Panel) ValidateProxy(proxy string, targetUrls []string) error {
	proxyURL, err := url.ParseRequestURI(proxy)
	if err != nil || proxyURL.Hostname() == "" || (proxyURL.Scheme != "http" && proxyURL.Scheme != "https" && proxyURL.Scheme != "socks5") {
		return errors.New("invalid proxy url")
	}
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		Timeout:   8 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	for _, targetURL := range targetUrls {
		resp, err := client.Get(targetURL)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusProxyAuthRequired {
			return errors.New("proxy authentication failed")
		}
		if resp.StatusCode >= http.StatusInternalServerError {
			return fmt.Errorf("proxy target returned status %d", resp.StatusCode)
		}
	}
	return nil
}

func (self Panel) MakeUpdateCommand(params map[string]any) (string, error) {
	logFileName, ok := params["logFileName"].(string)
	if !ok || logFileName == "" {
		return "", errors.New("invalid update log file name")
	}
	args := map[string]any{}
	if raw, exists := params["params"]; exists && raw != nil {
		var ok bool
		args, ok = raw.(map[string]any)
		if !ok {
			return "", errors.New("invalid update params")
		}
		for key := range args {
			if !function.InArray(panelUpdateAllowedArgKeys, key) {
				return "", fmt.Errorf("invalid update param key: %s", key)
			}
		}
	} else {
		params["params"] = args
	}
	dpanelInfo := (Setting{}).GetDPanelInfo()

	if dpanelInfo.RunIn != types2.DPanelRunInContainer {
		if _, exists := args["data-path"]; !exists {
			executablePath, err := os.Executable()
			if err != nil {
				return "", err
			}
			args["data-path"] = filepath.Dir(executablePath)
		}
	}

	templateParams := make(map[string]any, len(params)+3)
	for key, value := range params {
		templateParams[key] = value
	}

	templateParams["type"] = dpanelInfo.RunIn
	if dpanelInfo.RunIn == types2.DPanelRunInContainer {
		mounts := dpanelInfo.DataMounts
		if len(mounts) == 0 || mounts[0].Dest != "/dpanel" {
			return "", function.ErrorMessage(define.ErrorMessageCommonNotFoundDPanel)
		}
		seen := make(map[string]struct{}, len(mounts))
		templateMounts := make([]map[string]any, 0, len(mounts))
		for _, mount := range mounts {
			if mount.Host == "" || (mount.Type != "bind" && mount.Type != "volume") ||
				!path.IsAbs(mount.Dest) || path.Clean(mount.Dest) != mount.Dest ||
				(mount.Dest != "/dpanel" && !strings.HasPrefix(mount.Dest, "/dpanel/")) {
				return "", fmt.Errorf("invalid dpanel data mount %q", mount.Dest)
			}
			if _, exists := seen[mount.Dest]; exists {
				return "", fmt.Errorf("duplicate dpanel data mount %q", mount.Dest)
			}
			seen[mount.Dest] = struct{}{}
			templateMounts = append(templateMounts, function.StructToMap(mount))
		}
		templateParams["mounts"] = templateMounts
		templateParams["installerLogPath"] = filepath.Join("/dpanel", "logs", logFileName)
		dockerSockHost := ""
		for _, mount := range dpanelInfo.ContainerInfo.Mounts {
			if mount.Destination == "/var/run/docker.sock" {
				dockerSockHost = mount.Source
				break
			}
		}
		if dockerSockHost == "" {
			return "", errors.New("dpanel docker socket mount not found")
		}
		templateParams["dockerSockHost"] = dockerSockHost
	} else {
		storagePath := storage.Local{}.GetStorageLocalPath()
		if storagePath == "" {
			return "", errors.New("dpanel storage path not found")
		}
		templateParams["installerLogPath"] = filepath.Join(storagePath, "logs", logFileName)
	}

	commandTemplate, err := template.New("panel-update-command").Funcs(template.FuncMap{
		"shellSafe": function.SafeShell,
	}).Parse(panelUpdateCommandTemplate)
	if err != nil {
		return "", err
	}

	commandBuffer := new(bytes.Buffer)
	err = commandTemplate.Execute(commandBuffer, templateParams)
	if err != nil {
		return "", err
	}
	return commandBuffer.String(), nil
}

func (self Panel) ClearInstallerImage(sdk *docker.Client) {
	ctx, cancel := context.WithTimeout(sdk.Ctx, 15*time.Minute)
	defer cancel()
	imageList, err := sdk.Client.ImageList(ctx, image.ListOptions{
		Filters: filters.NewArgs(
			filters.Arg("reference", "dpanel/installer:*"),
			filters.Arg("reference", "docker.io/dpanel/installer:*"),
			filters.Arg("reference", "registry.cn-hangzhou.aliyuncs.com/dpanel/installer:*"),
		),
	})
	if err != nil {
		slog.Warn("panel upgrade list installer image", "env", sdk.Name, "error", err)
		return
	}
	for _, item := range imageList {
		function.Wait(ctx, item.ID, func(imageID string) bool {
			containerList, err := sdk.Client.ContainerList(ctx, container.ListOptions{
				All:     true,
				Filters: filters.NewArgs(filters.Arg("ancestor", imageID)),
			})
			if err != nil {
				slog.Warn("panel upgrade list installer container", "env", sdk.Name, "image", imageID, "error", err)
				return true
			}
			// 新面板启动时安装器仍可能在收尾，等待 --rm 完成，不停止或删除容器。
			if len(containerList) > 0 {
				return false
			}
			if _, err := sdk.Client.ImageRemove(ctx, imageID, image.RemoveOptions{}); err != nil && !errdefs.IsNotFound(err) {
				slog.Warn("panel upgrade remove installer image", "env", sdk.Name, "image", imageID, "error", err)
			}
			return true
		}, nil)
	}
	if ctx.Err() != nil {
		slog.Warn("panel upgrade wait installer cleanup", "env", sdk.Name, "error", ctx.Err())
	}
}
