// Package disk makes changes survive a power failure. It is a package of its own so that only
// sysrun and its test helper can reach Sync: Go lets nothing outside of internal/sysrun import it.
package disk

import "os"

// Sync writes a file or directory to the disk. Only package sysruntest replaces it, for tests, most
// of which would otherwise only wait for the disk.
var Sync = (*os.File).Sync
