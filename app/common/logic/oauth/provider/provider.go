package provider

import (
	"fmt"

	"github.com/donknap/dpanel/app/common/logic/oauth"
	"github.com/donknap/dpanel/common/function"
)

func GetList() []oauth.Item {
	result := make([]oauth.Item, 0)
	for _, driver := range []oauth.Provider{Fnnas{}, Github{}} {
		if item, ok := driver.Item(); ok {
			result = append(result, item)
		}
	}
	return result
}

func New(name string) (oauth.Provider, error) {
	switch name {
	case oauth.ProviderFnnas:
		return Fnnas{AuthorizationServer: oauth.AuthorizationServer{
			Provider:    name,
			RedirectURI: function.RouterUri(fnnasCallbackPath),
		}}, nil
	case oauth.ProviderGithub:
		return Github{}, nil
	case oauth.ProviderPasskey:
		return Passkey{}, nil
	case oauth.ProviderSynology:
		return Synology{AuthorizationServer: oauth.AuthorizationServer{
			Provider:    name,
			RedirectURI: function.RouterUri(synologyCallbackPath),
		}}, nil
	default:
		return nil, fmt.Errorf("unsupported oauth provider: %s", name)
	}
}
