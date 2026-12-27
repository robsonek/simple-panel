package agent

import (
	"encoding/binary"
	"testing"

	"golang.org/x/sys/unix"
)

func TestWhatTheKernelSaysAboutTables(t *testing.T) {
	message := func(kind uint16, table string) []byte {
		data := append([]byte{unix.NFPROTO_INET, 0, 0, 0}, table+"\x00"...)
		for len(data)%4 != 0 {
			data = append(data, 0)
		}
		header := make([]byte, unix.NLMSG_HDRLEN)
		binary.NativeEndian.PutUint32(header, uint32(len(header)+len(data)))
		binary.NativeEndian.PutUint16(header[4:], unix.NFNL_SUBSYS_NFTABLES<<8|kind)
		return append(header, data...)
	}
	other := message(unix.NFT_MSG_DELTABLE, "filter")
	for what, c := range map[string]struct {
		said []byte
		want bool
	}{
		"nothing":                 {nil, false},
		"another table":           {other, false},
		"a table that starts so":  {message(unix.NFT_MSG_DELTABLE, "simple_panel2"), false},
		"the table":               {message(unix.NFT_MSG_DELTABLE, networkTable), true},
		"the table after another": {append(other[:len(other):len(other)], message(unix.NFT_MSG_DELTABLE, networkTable)...), true},
		"a rule":                  {message(unix.NFT_MSG_DELRULE, networkTable), true},
		"a new rule":              {message(unix.NFT_MSG_NEWRULE, networkTable), true},
		"an element":              {message(unix.NFT_MSG_DELSETELEM, networkTable), true},
		"half a message":          {message(unix.NFT_MSG_DELTABLE, "filter")[:20], true},
	} {
		if got := aboutNetwork(c.said); got != c.want {
			t.Errorf("%s: %t", what, got)
		}
	}
}
