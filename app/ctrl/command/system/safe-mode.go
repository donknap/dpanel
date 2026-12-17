package system

import (
	"github.com/donknap/dpanel/app/ctrl/sdk/proxy"
	"github.com/donknap/dpanel/app/ctrl/sdk/types/common"
	"github.com/donknap/dpanel/app/ctrl/sdk/utils"
	"github.com/spf13/cobra"
)

type SafeMode struct{}

func (self SafeMode) GetName() string {
	return "system:safe-mode"
}

func (self SafeMode) GetDescription() string {
	return "Suspend two-factor authentication for 60 seconds for all clients"
}

func (self SafeMode) Configure(cmd *cobra.Command) {
	cmd.Args = cobra.NoArgs
}

func (self SafeMode) Handle(cmd *cobra.Command, args []string) {
	client, err := proxy.NewProxyClient()
	if err != nil {
		utils.Result{}.Error(err)
		return
	}
	option := common.CacheOption{
		Key:   "safeMode",
		Value: "1",
		Keep:  60,
	}
	result, err := client.CommonCache(option)
	if err != nil {
		utils.Result{}.Error(err)
		return
	}
	if !result.Found || result.Value != option.Value {
		utils.Result{}.Errorf("the server did not confirm the safe mode cache write")
		return
	}
	utils.Result{}.Success(map[string]any{"durationSeconds": option.Keep})
}
