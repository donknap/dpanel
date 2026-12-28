package logic

import (
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"log/slog"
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

type OAuthApp struct{}

type OAuthAppCreateOption struct {
	UserId           int32
	RegenerateSecret bool
}

func (self OAuthApp) createOAuthApp(name string, option *OAuthAppCreateOption) (*accessor.OAuthApp, error) {
	if option == nil {
		option = &OAuthAppCreateOption{}
	}
	if name == "" || strings.HasPrefix(name, "thirdparty.") || option.UserId < 0 {
		return nil, errors.New("invalid OAuth client")
	}
	var user *entity.Setting
	var err error
	if option.UserId == 0 {
		user, err = (User{}).GetFounderUser()
	} else {
		user, err = self.getUser(option.UserId)
	}
	if err != nil {
		return nil, err
	}

	lock := storage.NewMutex("oauth:app:" + name)
	lock.Lock()
	defer lock.Unlock()

	app, err := self.GetByName(name)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		app = &accessor.OAuthApp{Name: name, Id: rand.Text(), UserId: user.ID}
	} else if err != nil {
		return nil, err
	} else if app.Name != name || app.Id == "" || app.UserId != user.ID {
		return nil, errors.New("invalid OAuth client")
	} else if !option.RegenerateSecret {
		if !strings.HasPrefix(app.Secret, function.CryptoPrefix) {
			return nil, errors.New("invalid OAuth client secret")
		}
		app.Secret, err = function.RSADecode(app.Secret, nil)
		if err != nil {
			return nil, err
		}
		if app.Secret == "" {
			return nil, errors.New("empty OAuth client secret")
		}
		return app, nil
	}

	secret := rand.Text()
	app.Secret, err = function.RSAEncode(secret)
	if err != nil {
		return nil, err
	}
	if err = (Setting{}).Save(&entity.Setting{
		GroupName: SettingGroupOauth,
		Name:      app.Name,
		Value:     &accessor.SettingValueOption{OAuthApp: app},
	}); err != nil {
		return nil, err
	}
	app.Secret = secret
	return app, nil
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
