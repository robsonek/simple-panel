package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	operations "github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/ident"
)

func TestDeletingASiteAsksForItsName(t *testing.T) {
	domain, err := ident.ParseDomain("shop.test")
	if err != nil {
		t.Fatal(err)
	}
	tty, open := typed("yes", "", "other.test", " Shop.test ")
	if err := confirmDeletion(t.Context(), domain, operations.DeleteOptions{}, open); err != nil {
		t.Fatal(err)
	}
	asked := tty.String()
	if n := strings.Count(asked, "nothing was deleted yet"); n != 3 || !strings.Contains(asked, "deletes shop.test") || !strings.Contains(asked, "A last backup is made first") {
		t.Errorf("%d refusals: %s", n, asked)
	}
	tty, open = typed("shop.test")
	if err := confirmDeletion(t.Context(), domain, operations.DeleteOptions{WithoutBackup: true}, open); err != nil || !strings.Contains(tty.String(), "WITHOUT a last backup") {
		t.Errorf("%v: %s", err, tty.String())
	}
	if _, open = typed("other.test"); confirmDeletion(t.Context(), domain, operations.DeleteOptions{}, open) == nil {
		t.Error("deleted without its name")
	}
	if err := confirmDeletion(t.Context(), domain, operations.DeleteOptions{}, noTerminal); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Errorf("without a terminal: %v", err)
	}
	stopped, stop := context.WithCancel(t.Context())
	stop()
	silent, _ := io.Pipe()
	open = func() (io.ReadWriteCloser, error) { return &terminal{Reader: silent}, nil }
	if !errors.Is(confirmDeletion(stopped, domain, operations.DeleteOptions{}, open), context.Canceled) {
		t.Error("asks on after Ctrl-C")
	}
}

func TestSiteCommandKnowsItsFlags(t *testing.T) {
	for _, args := range [][]string{{}, {"delete"}, {"delete", "shop.test", "--no"}, {"delete", "shop.test", "--yes", "x"}, {"delete", "shop.test", "--drop-previous-tables"}, {"delete", "--first-name"}, {"delete", "--first-name", "x"}, {"delete", "--first-name", "shop.test", "--no"}} {
		var out, errs bytes.Buffer
		if code := siteCommand(t.Context(), args, &out, &errs); code != 2 || !strings.Contains(errs.String(), "--yes") {
			t.Errorf("%v: %d %s", args, code, errs.String())
		}
	}
}
