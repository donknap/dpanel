package define

const (
	StoreTypeDPanel        = "dpanel"
	StoreTypeOnePanel      = "1panel"
	StoreTypeOnePanelLocal = "1panel-local"
	StoreTypePortainer     = "portainer"
	StoreTypeCasaOs        = "casaos"
	StoreTypeBaoTa         = "baota"
)

const (
	StoreAppCapCredential = "api.credential"
	StoreAppCapSocket     = "api.sock"
	StoreEnvAppID         = "DP_PLUGIN_APP_ID"
	StoreEnvAppSecret     = "DP_PLUGIN_APP_SECRET"
	PluginEnvDataHost     = "DP_PLUGIN_DATA_HOST"
	PluginEnvDataVolume   = "DP_PLUGIN_DATA_VOLUME"
)

const (
	StoreSystemPluginName          = "dpanel-plugin"
	StoreSystemPluginBetaImage     = "dpanel/plugin:beta"
	StoreSystemPluginRepositoryURL = "https://github.com/DPanel-dev/plugin"
	StoreSystemPluginZipURL        = StoreSystemPluginRepositoryURL + "/releases/latest/download/store.zip"
)

const (
	StoreTypeOnePanelNetwork = "1panel-network"
	StoreTypeBaoTaNetwork    = "baota_net"
)

const (
	_ = iota
	StoreEnvContainerName
	StoreEnvImageName
	StoreEnvWebsiteDir
	StoreEnvCodeDir
	StoreEnvHostIp
	StoreEnvHostPort
	StoreEnvContainerPort
	StoreEnvRunScript
	StoreEnvVersion
	StoreEnvLimitCpu
	StoreEnvLimitMemory
	StoreEnvDBHost
	StoreEnvDBPort
)
