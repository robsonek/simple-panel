package agent

import (
	"encoding/json"
	"log/slog"
	"net/netip"

	"github.com/robsonek/simple-panel/internal/api"
)

// Ungated are the addresses that are not asked for the password in front of the panel, as the record of
// the setup has them.
type Ungated []netip.Prefix

// UnmarshalJSON leaves nobody out if the list is damaged: everybody is asked for the password then, and
// the rest of the record still counts.
func (u *Ungated) UnmarshalJSON(data []byte) error {
	var list []netip.Prefix
	err := json.Unmarshal(data, &list)
	if err == nil {
		err = api.CheckGateExcept(list)
	}
	if err != nil {
		slog.Error("the list of addresses that are not asked for the password in front of the panel is damaged, so everybody is", "error", err)
		list = nil
	}
	*u = list
	return nil
}
