package function

import (
	"path"

	"github.com/we7coreteam/w7-rangine-go/v2/pkg/support/facade"
)

func RouterBaseurl() string {
	base := "/"
	if v := facade.Config.GetString("system.baseurl"); v != "" {
		base = path.Join("/", v)
	}
	return path.Join(base)
}

func RouterUri(url string) string {
	return path.Join(RouterBaseurl(), url)
}

func RouterRootApi() string {
	return path.Join(RouterBaseurl(), "/dpanel/api")
}

func RouterRootWs() string {
	return path.Join(RouterBaseurl(), "/dpanel/ws")
}

func RouterRootPlugin() string {
	return path.Join(RouterBaseurl(), "/dpanel/plugin/proxy")
}

func RouterPluginProxy() string {
	return RouterRootPlugin() + "/:pluginName/:entryName/*path"
}

func RouterApiUri(url string) string {
	return path.Join(RouterRootApi(), url)
}
