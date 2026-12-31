package provider

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/donknap/dpanel/app/common/logic"
	"github.com/donknap/dpanel/app/common/logic/oauth"
	"github.com/donknap/dpanel/common/accessor"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/storage"
	"github.com/donknap/dpanel/common/types/define"
	"gorm.io/gorm"
)

var (
	errGithubBindRequired = errors.New("github account binding required")
	githubSessionLock     sync.Mutex
	githubClient          = &http.Client{
		Timeout:       15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
)

type Github struct{}

type githubSession struct {
	State        string
	CodeVerifier string
	ClientID     string
	RedirectURI  string
}

func (self Github) getApp() (*accessor.OAuthApp, error) {
	app, err := (logic.OAuthApp{}).GetByName(logic.SettingGroupOauthGithub)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(app.Id) == "" || !strings.HasPrefix(app.Secret, function.CryptoPrefix) {
		return nil, errors.New("invalid github oauth credentials")
	}
	if app.ExternalUserID == "" {
		return nil, errGithubBindRequired
	}
	id, err := strconv.ParseUint(app.ExternalUserID, 10, 64)
	if err != nil || id == 0 || strconv.FormatUint(id, 10) != app.ExternalUserID {
		return nil, errors.New("invalid github user id")
	}
	if err := app.Validate(); err != nil {
		return nil, err
	}
	return app, nil
}

func (self Github) Item() (oauth.Item, bool) {
	if _, err := self.getApp(); err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) && !errors.Is(err, errGithubBindRequired) {
			slog.Error("load github oauth config", "error", err)
		}
		return oauth.Item{}, false
	}
	return oauth.Item{
		Provider:     oauth.ProviderGithub,
		Name:         oauth.ProviderGithub,
		AuthorizeURL: function.RouterApiUri("/common/user/oauth/authorize") + "?provider=" + oauth.ProviderGithub,
	}, true
}

func (self Github) SessionID() *http.Cookie {
	return &http.Cookie{
		Name:     "DPanelOAuthSession-" + oauth.ProviderGithub,
		MaxAge:   int(oauth.SessionTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	}
}

func (self Github) Authorize(_ *http.Request) (*oauth.AuthorizeResult, error) {
	app, err := self.getApp()
	if err != nil {
		return nil, err
	}
	sessionID := rand.Text()
	session := githubSession{
		State:        rand.Text(),
		CodeVerifier: rand.Text() + rand.Text(),
		ClientID:     app.Id,
		RedirectURI:  app.RedirectURI,
	}
	storage.Cache.Set("oauth:github:"+sessionID, session, oauth.SessionTTL)
	challenge := sha256.Sum256([]byte(session.CodeVerifier))
	query := url.Values{
		"client_id":             {app.Id},
		"redirect_uri":          {app.RedirectURI},
		"state":                 {session.State},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(challenge[:])},
		"code_challenge_method": {"S256"},
	}
	return &oauth.AuthorizeResult{
		RedirectURL: "https://github.com/login/oauth/authorize?" + query.Encode(),
		SessionID:   sessionID,
	}, nil
}

func (self Github) Exchange(option oauth.ExchangeOption) (string, error) {
	if option.Code == "" || option.State == "" || option.SessionID == "" {
		return "", function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	key := "oauth:github:" + option.SessionID
	githubSessionLock.Lock()
	session, ok := storage.LoadCache[githubSession](key)
	if !ok || session.State != option.State || (option.RedirectURI != "" && option.RedirectURI != session.RedirectURI) {
		githubSessionLock.Unlock()
		return "", function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	storage.Cache.Delete(key)
	githubSessionLock.Unlock()

	app, err := self.getApp()
	if err != nil {
		return "", err
	}
	if app.Id != session.ClientID || app.RedirectURI != session.RedirectURI {
		return "", function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	userID, err := self.getIdentity(app, option.Code, session.CodeVerifier)
	if err != nil {
		return "", err
	}
	if userID != app.ExternalUserID {
		return "", function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	founder, err := (logic.User{}).GetFounderUser()
	if err != nil {
		return "", err
	}
	return (logic.User{}).GetUserOauthToken(founder, logic.UserTokenOption{})
}

func (self Github) getIdentity(app *accessor.OAuthApp, code, verifier string) (string, error) {
	secret, err := function.RSADecode(app.Secret, nil)
	if err != nil {
		return "", fmt.Errorf("decode github oauth client secret: %w", err)
	}
	if secret == "" {
		return "", function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	form := url.Values{
		"client_id":     {app.Id},
		"client_secret": {secret},
		"redirect_uri":  {app.RedirectURI},
		"code":          {code},
		"code_verifier": {verifier},
	}
	request, err := http.NewRequest(http.MethodPost, "https://github.com/login/oauth/access_token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var token struct {
		AccessToken string `json:"access_token"`
	}
	if err = self.request(request, &token); err != nil {
		return "", err
	}
	if token.AccessToken == "" {
		return "", function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	request, err = http.NewRequest(http.MethodGet, "https://api.github.com/user", nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("Authorization", "Bearer "+token.AccessToken)
	var user struct {
		ID uint64 `json:"id"`
	}
	if err = self.request(request, &user); err != nil {
		return "", err
	}
	return strconv.FormatUint(user.ID, 10), nil
}

func (self Github) request(request *http.Request, result any) error {
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "DPanel")
	response, err := githubClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("github %s: HTTP %d", request.URL.Path, response.StatusCode)
	}
	if err = json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(result); err != nil {
		return fmt.Errorf("decode github %s response: %w", request.URL.Path, err)
	}
	return nil
}
