package system

import (
	"errors"
	"maps"
	"regexp"
	"strings"

	"github.com/donknap/dpanel/app/common/logic"
	"github.com/donknap/dpanel/app/ctrl/sdk/proxy"
	"github.com/donknap/dpanel/app/ctrl/sdk/types/common"
	"github.com/donknap/dpanel/app/ctrl/sdk/utils"
	"github.com/donknap/dpanel/common/dao"
	"github.com/google/uuid"
	"github.com/gookit/color"
	"github.com/spf13/cobra"
	"gorm.io/gorm"
)

type Reset struct{}

var securityEntrancePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+(?:/[A-Za-z0-9_-]+)*$`)

func (self Reset) GetName() string {
	return "system:reset"
}

func (self Reset) GetDescription() string {
	return "Reset system credentials, security entrance, cache, or online users"
}

func (self Reset) Configure(cmd *cobra.Command) {
	cmd.Flags().String("username", "", "Reset the username; without a value, generate a random username and password")
	usernameFlag := cmd.Flags().Lookup("username")
	usernameFlag.NoOptDefVal = uuid.New().String()[24:]
	cmd.Flags().String("password", "", "Set the password; omitted with --username generates a random password")
	cmd.Flags().String("entrance", "", "Set security entrance: no value for random, none to disable, or a relative path")
	entranceFlag := cmd.Flags().Lookup("entrance")
	entranceFlag.NoOptDefVal = uuid.New().String()[24:30]
	cmd.Flags().Bool("cache", false, "Clear rebuildable caches, notices, Docker events, and temporary files")
	cmd.Flags().Bool("online-user", false, "Invalidate all online users")
	cmd.Flags().Bool("two-fa", false, "Permanently remove the two-factor authentication settings and secret")
	cmd.Flags().Bool("passkey", false, "Turn off Passkey login without deleting settings or registered passkeys")
}

// ResetFounderUser updates the founder account directly in the local settings.
// It intentionally avoids the HTTP API so it can initialize an instance before
// an authenticated founder account exists.
func ResetFounderUser(username string, password string) (string, string, error) {
	founder, err := dao.Setting.
		Where(dao.Setting.GroupName.Eq(logic.SettingGroupUser)).
		Where(dao.Setting.Name.Eq(logic.SettingGroupUserFounder)).First()
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", "", err
	}

	if username == "" {
		username = uuid.New().String()[24:]
	}
	if password == "" {
		password = uuid.New().String()[24:]
	}

	if founder == nil {
		if _, err := (logic.User{}).CreateFounderUser(username, password); err != nil {
			return "", "", err
		}
		return username, password, nil
	}
	if founder.Value == nil {
		return "", "", errors.New("founder user data is invalid")
	}

	founder.Value.Username = username
	founder.Value.Salt = uuid.NewString()
	founder.Value.Password = (logic.User{}).GetMd5Password(password, username, founder.Value.Salt)
	if err := dao.Setting.Save(founder); err != nil {
		return "", "", err
	}
	return username, password, nil
}

func (self Reset) Handle(cmd *cobra.Command, args []string) {
	username, _ := cmd.Flags().GetString("username")
	password, _ := cmd.Flags().GetString("password")
	entranceValue, _ := cmd.Flags().GetString("entrance")
	clearCache, _ := cmd.Flags().GetBool("cache")
	onlineUser, _ := cmd.Flags().GetBool("online-user")
	resetTwoFa, _ := cmd.Flags().GetBool("two-fa")
	resetPasskey, _ := cmd.Flags().GetBool("passkey")
	resetUser := cmd.Flags().Changed("username")
	explicitRemoteReset := cmd.Flags().Changed("entrance") || clearCache || onlineUser

	if !resetUser && password != "" {
		color.Errorln("--password requires --username")
		return
	}
	if !resetUser && !explicitRemoteReset && !resetTwoFa && !resetPasskey {
		color.Errorln("at least one reset option is required")
		return
	}
	if cmd.Flags().Changed("entrance") && entranceValue != "" && !strings.EqualFold(entranceValue, "none") && !securityEntrancePattern.MatchString(entranceValue) {
		color.Errorln("--entrance may contain only letters, numbers, hyphens, underscores, and path separators")
		return
	}

	result := make(map[string]any)
	setting := logic.Setting{}
	if resetPasskey {
		row, err := setting.GetValue(logic.SettingGroupSetting, logic.SettingGroupSettingPasskey)
		if err != nil {
			color.Errorln("Error:", err)
			return
		}
		if row.Value.Passkey != nil && row.Value.Passkey.Enable {
			row.Value.Passkey.Enable = false
			if err := setting.Save(row); err != nil {
				color.Errorln("Error:", err)
				return
			}
		}
		result["passkey"] = false
	}
	if resetTwoFa {
		if err := setting.Delete(logic.SettingGroupSetting, logic.SettingGroupSettingTwoFa); err != nil {
			color.Errorln("Error:", err)
			return
		}
		result["twoFa"] = false
	}
	if resetUser {
		resetUsername, resetPassword, err := ResetFounderUser(username, password)
		if err != nil {
			color.Errorln("Error:", err)
			return
		}
		result["username"] = resetUsername
		result["password"] = resetPassword
	}

	if !explicitRemoteReset && !resetUser {
		utils.Result{}.Success(result)
		return
	}

	var entrance *string
	if cmd.Flags().Changed("entrance") {
		if strings.EqualFold(entranceValue, "none") {
			entranceValue = ""
		}
		entrance = &entranceValue
	}

	proxyClient, err := proxy.NewProxyClient()
	if err != nil {
		color.Errorln("Error:", err)
		return
	}
	remoteResult, err := proxyClient.CommonReset(common.ResetOption{
		Entrance:   entrance,
		Cache:      clearCache,
		OnlineUser: onlineUser || resetUser,
	})
	if err != nil {
		if resetUser && !explicitRemoteReset {
			color.Warnln("Warning: founder reset succeeded, but failed to invalidate online users:", err)
			utils.Result{}.Success(result)
			return
		}
		color.Errorln("Error:", err)
		return
	}
	maps.Copy(result, remoteResult)
	utils.Result{}.Success(result)
}
