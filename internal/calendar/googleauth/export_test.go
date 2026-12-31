package googleauth

import (
	"google.golang.org/api/option"
)

func optionEndpoint(base string) option.ClientOption {
	return option.WithEndpoint(base + "/calendar/v3/")
}
