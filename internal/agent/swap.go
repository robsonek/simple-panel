package agent

import "context"

// The setup makes the swap, see package setup. Only its unit comes from a template.
const (
	// SwapUnit has the name that systemd wants for SwapFile.
	SwapUnit = "swapfile.swap"
	SwapFile = "/swapfile"
	SwapPath = unitDir + "/" + SwapUnit

	// swapWanted is the link that turns the unit on. The setup makes it last, and it stays if somebody deletes the unit.
	swapWanted = unitDir + "/swap.target.wants/" + SwapUnit
	swapMarker = "swap" // no domain, like nginxMarker
)

// SwapConf is what systemd is told about the swap.
func SwapConf() []byte { return render("swapfile.swap", nil) }

// swapFiles is empty on a server that has none from the setup, because it has other swap or too little room.
func (a *Agent) swapFiles() ([]file, error) {
	if there, err := a.exists(swapWanted); err != nil || !there {
		return nil, err
	}
	return []file{{path: SwapPath, data: SwapConf(), mode: 0o644}}, nil
}

// renewSwap leaves the swap as it is: what is new counts from the next start of the server on.
func (a *Agent) renewSwap(ctx context.Context) error {
	files, err := a.swapFiles()
	if err != nil || len(files) == 0 {
		return err
	}
	c, err := a.newChange(swapMarker, files...)
	if err != nil || !c.pending() {
		return err
	}
	return c.commit(func() error { return nil }, func() error { return a.systemctl(ctx, "daemon-reload") },
		func(_ context.Context, restore func() error) error { return restore() })
}
