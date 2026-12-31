package logic

import (
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"log/slog"
	"slices"
	"strings"

	"github.com/donknap/dpanel/common/accessor"
	"github.com/donknap/dpanel/common/dao"
	"github.com/donknap/dpanel/common/entity"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/storage"
	"github.com/donknap/dpanel/common/types/define"
	"gorm.io/datatypes"
	"gorm.io/gen"
	"gorm.io/gorm"
)

type OAuthApp accessor.OAuthApp

const OAuthCredentialLock = "oauth:credential"

type OAuthAppCreateOption struct {
	Id          string `json:"id"`
	Name        string `json:"name" binding:"required_without=Id"`
	Description string `json:"description"`
	ExpireAt    *int64 `json:"expireAt"`
}

// 管理入口保留过期应用，允许用户重置密钥并续期。
func (self OAuthApp) CredentialQuery() dao.ISettingDo {
	return dao.Setting.Where(dao.Setting.GroupName.Eq(SettingGroupOauth), dao.Setting.Name.NotLike("thirdparty.%")).
		Where(gen.Cond(datatypes.JSONQuery("value").Equals(self.UserId, "oauthApp", "userId"))...)
}

func (self OAuthApp) GetCredential(id string) (*entity.Setting, error) {
	row, err := self.CredentialQuery().Where(gen.Cond(datatypes.JSONQuery("value").Equals(id, "oauthApp", "id"))...).First()
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	if row == nil || row.Value == nil || row.Value.OAuthApp == nil {
		return nil, function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted)
	}
	return row, nil
}

func (self OAuthApp) UpdateCredential(row *entity.Setting) error {
	result, err := self.CredentialQuery().Where(dao.Setting.ID.Eq(row.ID)).Select(dao.Setting.Value).Updates(row)
	if err != nil {
		return err
	}
	if result.RowsAffected == 0 {
		return function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted)
	}
	return nil
}

func (self OAuthApp) IssueSecret(option OAuthAppCreateOption) (*OAuthApp, error) {
	option.Name = strings.TrimSpace(option.Name)
	if option.Id == "" && (option.Name == "" || strings.HasPrefix(strings.ToLower(option.Name), "thirdparty.")) {
		return nil, errors.New("invalid OAuth client name")
	}

	lock := storage.NewMutex(OAuthCredentialLock)
	lock.Lock()
	defer lock.Unlock()

	var row *entity.Setting
	var err error
	if option.Id == "" {
		row, err = dao.Setting.Where(dao.Setting.GroupName.Eq(SettingGroupOauth), dao.Setting.Name.Eq(option.Name)).First()
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
		if row != nil {
			return nil, function.ErrorMessage(define.ErrorMessageCommonIdAlreadyExists, "name", option.Name)
		}
		row = &entity.Setting{
			GroupName: SettingGroupOauth,
			Name:      option.Name,
			Value: &accessor.SettingValueOption{OAuthApp: &accessor.OAuthApp{
				Name:        option.Name,
				Description: option.Description,
				Id:          "ak_" + rand.Text(),
				UserId:      self.UserId,
				Enable:      true,
				Permission:  self.Permission,
			}},
		}
	} else {
		row, err = self.GetCredential(option.Id)
		if err != nil {
			return nil, err
		}
	}
	app := row.Value.OAuthApp
	if option.ExpireAt != nil {
		app.ExpireAt = *option.ExpireAt
	}
	if app.IsExpire() {
		return nil, errors.New("invalid OAuth credential expiration time")
	}
	secret := "sk_" + rand.Text()
	app.Secret, err = function.RSAEncode(secret)
	if err != nil {
		return nil, err
	}
	if option.Id == "" {
		err = dao.Setting.Create(row)
	} else {
		err = self.UpdateCredential(row)
	}
	if err != nil {
		return nil, err
	}
	return &OAuthApp{Id: app.Id, Secret: secret}, nil
}

func (self *OAuthApp) GetPermission(envName string) *accessor.OAuthAppPermission {
	permission := self.Permission[envName]
	if permission == nil {
		return nil
	}
	result := *permission
	result.Api = slices.Clone(permission.Api)
	return &result
}

// SetPermission 仅在传入 nil 时撤销环境授权，空权限仍保留该环境。
func (self *OAuthApp) SetPermission(envName string, permission *accessor.OAuthAppPermission) error {
	if self.Name == "" || strings.HasPrefix(self.Name, "thirdparty.") || envName == "" {
		return errors.New("invalid OAuth client or environment")
	}
	lock := storage.NewMutex(OAuthCredentialLock)
	lock.Lock()
	defer lock.Unlock()

	// 从库中取密文和其他环境的最新授权，不能直接保存 self。
	app, err := self.GetByName(self.Name)
	if errors.Is(err, gorm.ErrRecordNotFound) && permission == nil {
		return nil
	}
	if err != nil {
		return err
	}
	if app.Name != self.Name || self.Id != "" && app.Id != self.Id {
		return errors.New("invalid OAuth client")
	}
	if permission == nil {
		if _, ok := app.Permission[envName]; !ok {
			return nil
		}
		delete(app.Permission, envName)
	} else {
		if app.Permission == nil {
			app.Permission = make(map[string]*accessor.OAuthAppPermission)
		}
		app.Permission[envName] = permission
	}
	err = (Setting{}).Save(&entity.Setting{
		GroupName: SettingGroupOauth,
		Name:      self.Name,
		Value:     &accessor.SettingValueOption{OAuthApp: app},
	})
	if err != nil {
		return err
	}
	self.Permission = app.Permission
	return nil
}

func (self OAuthApp) GetByName(name string) (*accessor.OAuthApp, error) {
	row, err := (Setting{}).GetValue(SettingGroupOauth, name)
	if err != nil {
		return nil, err
	}
	if row.Value.OAuthApp == nil {
		return nil, errors.New("oauth app is missing")
	}
	return row.Value.OAuthApp, nil
}

func (self OAuthApp) GetClientById(id string) (*OAuthApp, error) {
	// 第三方签发的凭据只能用于登录，不能用于向面板申请令牌。
	row, err := dao.Setting.Where(dao.Setting.GroupName.Eq(SettingGroupOauth), dao.Setting.Name.NotLike("thirdparty.%")).
		Where(gen.Cond(datatypes.JSONQuery("value").Equals(id, "oauthApp", "id"))...).First()
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	if row == nil || row.Value == nil || row.Value.OAuthApp == nil {
		return nil, function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	app := row.Value.OAuthApp
	if !app.Enable || app.IsExpire() {
		return nil, function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	return (*OAuthApp)(app), nil
}

func (self OAuthApp) Verify(id, secret string) (*entity.Setting, *OAuthApp, error) {
	if id == "" || secret == "" {
		return nil, nil, function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	app, err := self.GetClientById(id)
	if err != nil {
		return nil, nil, err
	}
	// RSADecode 兼容旧配置的明文，客户端凭据只接受 RSA 密文。
	if !strings.HasPrefix(app.Secret, function.CryptoPrefix) {
		return nil, nil, function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	clientSecret, err := function.RSADecode(app.Secret, nil)
	if err != nil {
		slog.Error("decode oauth app secret", "error", err)
		return nil, nil, function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	if subtle.ConstantTimeCompare([]byte(clientSecret), []byte(secret)) != 1 {
		return nil, nil, function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	user, err := self.getUser(app.UserId)
	if err != nil {
		return nil, nil, err
	}
	return user, app, nil
}

func (self OAuthApp) getUser(userId int32) (*entity.Setting, error) {
	user, err := (Setting{}).GetValueById(userId)
	if err != nil || user.GroupName != SettingGroupUser || user.Value == nil || user.Value.UserStatus == SettingGroupUserStatusDisable {
		return nil, function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	return user, nil
}
