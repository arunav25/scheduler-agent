package googleauth

import (
	"encoding/json"
	"errors"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

// configFromJSON reads a Desktop client file ("installed" key). A web client
// file has a "web" key and is refused.
func configFromJSON(b []byte) (*oauth2.Config, error) {
	var probe struct {
		Installed json.RawMessage `json:"installed"`
	}
	if json.Unmarshal(b, &probe) != nil || len(probe.Installed) == 0 {
		return nil, errors.New("not a desktop client")
	}
	return google.ConfigFromJSON(b, Scopes...)
}
