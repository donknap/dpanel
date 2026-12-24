package logic

import (
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"log/slog"
	"strings"
	"sync"

	"github.com/donknap/dpanel/common/accessor"
	"github.com/donknap/dpanel/common/dao"
	"github.com/donknap/dpanel/common/entity"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/types/define"
	"gorm.io/datatypes"
	"gorm.io/gen"
	"gorm.io/gorm"
)

var oauthAppLock sync.Mutex

type OAuthApp struct{}

func (self OAuthApp) Create(name string, userId int32) (id, secret string, err error) {
	id, secret = rand.Text(), rand.Text()
	err = self.Save(name, accessor.OAuthApp{Id: id, Secret: secret, UserId: userId})
	if err != nil {
		return "", "", err
	}
	return id, secret, nil
}

func (self OAuthApp) Save(name string, app accessor.OAuthApp) error {
	if strings.TrimSpace(name) == "" || strings.TrimSpace(app.Id) == "" || strings.TrimSpace(app.Secret) == "" {
		return errors.New("oauth app name, id and secret are required")
	}
	oauthAppLock.Lock()
	defer oauthAppLock.Unlock()
	if strings.HasPrefix(name, "thirdparty.") {
		if app.UserId != 0 || app.ExternalUserID == "" || app.RedirectURI == "" {
			return errors.New("invalid external oauth app")
		}
	} else {
		if _, err := self.getUser(app.UserId); err != nil {
			return err
		}
		if _, err := self.GetByName(name); err == nil {
			return function.ErrorMessage(define.ErrorMessageCommonIdAlreadyExists)
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	}
	secret, err := function.RSAEncode(app.Secret)
	if err != nil {
		return err
	}
	app.Secret = secret
	return (Setting{}).Save(&entity.Setting{
		GroupName: SettingGroupOauth,
		Name:      name,
		Value:     &accessor.SettingValueOption{OAuthApp: &app},
	})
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

func (self OAuthApp) Delete(name string) error {
	oauthAppLock.Lock()
	defer oauthAppLock.Unlock()
	return (Setting{}).Delete(SettingGroupOauth, name)
}

func (self OAuthApp) GetClientById(id string) (*accessor.OAuthApp, error) {
	// 第三方签发的凭据只能用于登录，不能用于向面板申请令牌。
	row, err := dao.Setting.Where(dao.Setting.GroupName.Eq(SettingGroupOauth), dao.Setting.Name.NotLike("thirdparty.%")).
		Where(gen.Cond(datatypes.JSONQuery("value").Equals(id, "oauthApp", "id"))...).First()
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	if row == nil || row.Value == nil || row.Value.OAuthApp == nil {
		return nil, function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	return row.Value.OAuthApp, nil
}

func (self OAuthApp) Verify(id, secret string) (*entity.Setting, error) {
	if id == "" || secret == "" {
		return nil, function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	app, err := self.GetClientById(id)
	if err != nil {
		return nil, err
	}
	// RSADecode 兼容旧配置的明文，客户端凭据只接受 RSA 密文。
	if !strings.HasPrefix(app.Secret, function.CryptoPrefix) {
		return nil, function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	clientSecret, err := function.RSADecode(app.Secret, nil)
	if err != nil {
		slog.Error("decode oauth app secret", "error", err)
		return nil, function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	if subtle.ConstantTimeCompare([]byte(clientSecret), []byte(secret)) != 1 {
		return nil, function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	return self.getUser(app.UserId)
}

func (self OAuthApp) getUser(userId int32) (*entity.Setting, error) {
	user, err := (Setting{}).GetValueById(userId)
	if err != nil || user.GroupName != SettingGroupUser || user.Value == nil || user.Value.UserStatus == SettingGroupUserStatusDisable {
		return nil, function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	return user, nil
}
