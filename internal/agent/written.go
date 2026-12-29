package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/rpc"
)

// A new version of the panel can bring other templates. The agent then writes the files again
// that nobody has changed since the panel wrote them. What somebody has changed by hand stays;
// the pages show it and offer to write it again.
//
// To tell one from the other, the hash of what is about to be written is recorded before each
// file, next to those from before. So a file is that of the panel at every moment, also if a
// change is cut off or rolled back.

const (
	writtenDir = stateDir + "/written"

	// keptHashes is how many contents of a file are remembered.
	keptHashes = 4

	// notYet is the first line of the record of a file that is only about to be created. Without it, a file whose
	// creation was cut off, by a full disk or a power cut, would count as deleted by somebody, and never come.
	notYet = "not-yet"
)

// ownFiles are the places of files that come from templates. Records, keys, passwords and
// certificates are not among them: they are data, and nobody may change them by hand.
var ownFiles = []string{nginxDir + "/", fpmDir + "/", unitDir + "/", crontabDir + "/", kernelConf, modulesConf, "/etc/fail2ban/", rotationPath, renewalHook, "/etc/mysql/", cronScript, cronStarter, programScript, programEnd, api.SiteBinDir + "/", apt.AutomaticConf}

func fromTemplate(path string) bool {
	if strings.HasPrefix(path, redisDir+"/") {
		return strings.HasSuffix(path, ".conf") // the records are next to them
	}
	return slices.ContainsFunc(ownFiles, func(place string) bool {
		return path == place || strings.HasSuffix(place, "/") && strings.HasPrefix(path, place)
	})
}

func writtenPath(path string) string {
	sum := sha256.Sum256([]byte(path))
	return filepath.Join(writtenDir, hex.EncodeToString(sum[:16]))
}

func hashOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// hashesOf returns what the panel has written to path, the last one first.
func (a *Agent) hashesOf(path string) ([]string, error) {
	data, err := os.ReadFile(a.at(writtenPath(path)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	hashes := strings.Fields(string(data))
	if err == nil && len(hashes) > 0 && hashes[0] == notYet {
		if there, err := a.exists(path); err != nil || !there {
			return nil, err // as if nobody had begun
		}
		hashes = hashes[1:]
	}
	if err == nil && len(hashes) == 0 {
		// None would say that the file is from before there were records, and so of the panel.
		return []string{"damaged"}, nil
	}
	return hashes, err
}

// recordWritten has to be called before data is written to path.
func (a *Agent) recordWritten(path string, data []byte) error { return a.recordAs(path, data, false) }

// recordAs is recordWritten. created says that this is the first time that there is such a file: then isThere has to follow.
func (a *Agent) recordAs(path string, data []byte, created bool) error {
	if !fromTemplate(path) {
		return nil
	}
	known, err := a.hashesOf(path)
	if err != nil {
		return err
	}
	hash := hashOf(data)
	if len(known) > 0 && known[0] == hash {
		return a.isThere(path)
	}
	known = append([]string{hash}, slices.DeleteFunc(known, func(h string) bool { return h == hash })...)
	if len(known) > keptHashes {
		// If this attempt fails, the present file comes back. After some of those it must still
		// be known as one of the panel, but only if it was.
		present, err := os.ReadFile(a.at(path))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if now := hashOf(present); err == nil && slices.Contains(known[keptHashes:], now) {
			known[keptHashes-1] = now
		}
		known = known[:keptHashes]
	}
	if created {
		known = append([]string{notYet}, known...)
	}
	uid, gid := a.owner(0, 0)
	if err := os.MkdirAll(a.at(writtenDir), 0o700); err != nil {
		return err
	}
	return a.write(a.at(writtenPath(path)), []byte(strings.Join(known, "\n")+"\n"), 0o600, uid, gid)
}

// isThere has to be called once a new file has been created, see notYet.
func (a *Agent) isThere(path string) error {
	record := a.at(writtenPath(path))
	data, err := os.ReadFile(record)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	hashes, begun := strings.CutPrefix(string(data), notYet+"\n")
	if err != nil || !begun {
		return err
	}
	if there, err := a.exists(path); err != nil || !there {
		return err
	}
	uid, gid := a.owner(0, 0)
	return a.write(record, []byte(hashes), 0o600, uid, gid)
}

// handmade reports whether somebody has changed or deleted a file after the panel wrote it. Of a
// file from before there were records nobody knows that, and it counts as not changed.
func (a *Agent) handmade(path string) (bool, error) {
	known, err := a.hashesOf(path)
	if err != nil || len(known) == 0 {
		return false, err
	}
	present, err := os.ReadFile(a.at(path))
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	return err == nil && !slices.Contains(known, hashOf(present)), err
}

// unknown reports whether there is no such file and no record of one.
func (a *Agent) unknown(path string) (bool, error) {
	if there, err := a.exists(path); err != nil || there {
		return false, err
	}
	known, err := a.hashesOf(path)
	return len(known) == 0, err
}

// neverWritten reports whether a file that is missing after a change was cut off is one that this
// change was about to create: its record comes first, and there is no other.
func (a *Agent) neverWritten(f file) (bool, error) {
	if there, err := a.exists(f.path); err != nil || there {
		return false, err
	}
	known, err := a.hashesOf(f.path)
	return len(known) == 1 && known[0] == hashOf(f.data), err
}

// derived returns f for content that was made from what is on the disk now. Only if that is a
// file of the panel, the new one is as well: the work of somebody stays his.
func (a *Agent) derived(f file, data []byte) (file, error) {
	known, err := a.hashesOf(f.path)
	if err != nil {
		return f, err
	}
	present, err := os.ReadFile(a.at(f.path))
	f.data, f.byHand = data, !slices.Contains(known, hashOf(present))
	return f, err
}

// recordFile is recordWritten for a file that is about to be written, and the last word about
// whether it may be: it refuses to replace the work of somebody, unless mustWrite has said for
// this very content that it goes. So a writer that has forgotten to ask fails. The writer calls isThere afterwards, or a new
// file counts as never created.
func (a *Agent) recordFile(f file) error {
	if f.byHand {
		return nil
	}
	edit, err := a.edited(f.path)
	if err != nil {
		return err
	}
	if edit != "" && edit != f.replaces && edit != hashOf(f.data) {
		return fmt.Errorf("%s was changed by somebody, and is not replaced without a word", f.path)
	}
	created, err := a.unknown(f.path)
	if err != nil {
		return err
	}
	return a.recordAs(f.path, f.data, created)
}

// edited returns the hash of the present content of a file if somebody has changed that after
// the panel wrote it, or "". One that is gone has nothing to lose.
func (a *Agent) edited(path string) (hash string, err error) {
	if !fromTemplate(path) {
		return "", nil
	}
	byHand, err := a.handmade(path)
	if err != nil || !byHand {
		return "", err
	}
	return a.presentHash(path)
}

// RecordWritten is recordWritten for the setup, which writes some of these files itself. It has to be called before and after
// that, see notYet.
func RecordWritten(root string, owner func(uid, gid int) (int, int), path string, data []byte) error {
	a := New(nil)
	a.root, a.owner = root, owner
	created, err := a.unknown(path)
	if err != nil {
		return err
	}
	return a.recordAs(path, data, created)
}

// ChangedByHand reports whether somebody has changed a file from a template after the panel wrote it, for
// commands of root that replace it and say so.
func ChangedByHand(root, path string) (bool, error) {
	a := New(nil)
	a.root = root
	edit, err := a.edited(path)
	return edit != "", err
}

// untouched reports whether nobody has changed a file since the panel wrote it, whatever the
// version was. One that is gone was deleted by somebody, unless this version is the first that
// has it.
func (a *Agent) untouched(f file) (bool, error) {
	known, err := a.hashesOf(f.path)
	if err != nil {
		return false, err
	}
	present, err := os.ReadFile(a.at(f.path))
	if errors.Is(err, fs.ErrNotExist) {
		return len(known) == 0, nil
	}
	if err != nil {
		return false, err
	}
	if len(known) > 0 {
		return slices.Contains(known, hashOf(present)), nil
	}
	// It was written before there were records.
	if alwaysWritten(f.path) {
		return true, nil
	}
	return bytes.Equal(present, f.data) || slices.ContainsFunc(earlier(f), func(before []byte) bool { return bytes.Equal(before, present) }), nil
}

var (
	// newInUnits is what sandbox.tmpl has got since then, in several places.
	newInUnits = regexp.MustCompile(`# Each connection takes one, (?s:.*?)\nLimitNOFILE=.*\n# None of these processes .*\nCapabilityBoundingSet=\n` +
		`|# Each of these services only has (?s:.*?)\nProtectKernelLogs=yes\n` +
		`|# Services of systemd answer everybody here (?s:.*?)\n(?:InaccessiblePaths=.*\n)+` +
		`|# Most ways to become root (?s:.*?)\nSystemCallFilter=.*\n` +
		`|# ProtectSystem leaves /run as it is(?s:.*?)\nReadOnlyPaths=/run\n` +
		`|# Nothing in these is for a site, (?s:.*?)\nInaccessiblePaths=-/var/lib/php/sessions\n` +
		`|` + swapLimit.String())
	// gentleEnd is what fpm.service.tmpl has got since then in the place of endBefore.
	gentleEnd = regexp.MustCompile(`# A restart, for example after an update of PHP, (?s:.*?)\nTimeoutStopSec=.*\n`)
	jailNote  = regexp.MustCompile(`(?m)^# These two leave SSH open\..*\n# back in:.*\n`)
	jailPort  = regexp.MustCompile(`(?m)^port = .*$`)
)

const endBefore = "TimeoutStopSec=5s\n"

// earlier returns what the version before there were records has written in the place of f, as
// far as that differs. Virtual hosts of sites are the matter of withPresentLimits.
func earlier(f file) [][]byte {
	switch {
	case f.path == jailConf:
		// The first one is that of SSH and names all ports, which all of them had.
		all := jailPort.Find(f.data)
		return [][]byte{jailPort.ReplaceAllLiteral(jailNote.ReplaceAll(f.data, nil), all)}
	case strings.HasPrefix(f.path, unitDir+"/"):
		return [][]byte{gentleEnd.ReplaceAllLiteral(newInUnits.ReplaceAll(f.data, nil), []byte(endBefore))}
	}
	return nil
}

// alwaysWritten reports whether the version before there were records wrote a file again at each
// start of the agent, whatever was in it: all of nginx but the virtual hosts of sites, the
// settings of the kernel and the rotation of logs.
func alwaysWritten(path string) bool {
	return path == PanelVhost || path == nginxDropIn || path == kernelConf || path == rotationPath || path == rotationTimer ||
		strings.HasPrefix(path, nginxDir+"/") && !strings.HasPrefix(path, vhostDir+"/")
}

// Three ways to deal with what somebody has changed, by the context of a change:
//
//   - Without a word, his file stays, and everything else is written, also what is gone.
//   - gently is for what nobody has asked for: what is gone stays gone as well.
//   - overwriting replaces it. Only what somebody has asked for in just these words may do that:
//     see TestWhoMayReplaceAFile, which has all of them.

type gentleKey struct{}

type overwriteKey struct{}

// overwriting returns a context for a change that replaces what somebody has changed by hand,
// and calls say, if it is not nil, for each file where that happens.
// Within gently it makes no difference. Everything that is called with it may do the same, without a
// place on the list of TestWhoMayReplaceAFile.
func overwriting(ctx context.Context, say rpc.Progress) context.Context {
	return context.WithValue(ctx, overwriteKey{}, say)
}

// gently returns a context for a change that nobody has asked for: it leaves alone what
// somebody has changed by hand, except for the files in force. Those are written if they still
// have the content that somebody has seen.
func gently(ctx context.Context, force ...api.ChangedFile) context.Context {
	return context.WithValue(ctx, gentleKey{}, force)
}

// presentHash returns the hash of a file, or "" if there is none.
func (a *Agent) presentHash(path string) (string, error) {
	data, err := os.ReadFile(a.at(path))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return hashOf(data), err
}

// asSeen returns an error if a file has another content than somebody has seen.
func (a *Agent) asSeen(f api.ChangedFile) error {
	now, err := a.presentHash(f.Path)
	if err == nil && now != f.Hash {
		err = rpc.Conflict(f.Path + " was changed since you were asked about it, so it was not written. Look at the change, and then ask for it again on the page Server")
	}
	return err
}

// mustWrite reports whether a file has to be written: it is not as it should be, and ctx does not
// say to leave it alone. Then f may be written, for which it is changed.
func (a *Agent) mustWrite(ctx context.Context, f *file) (bool, error) {
	wrong, err := a.check(*f)
	if err != nil {
		return false, err
	}
	if wrong == "" {
		// It may be from before there were records.
		return false, a.recordFile(*f)
	}
	if !fromTemplate(f.path) {
		return true, nil
	}
	if seen, gentle := ctx.Value(gentleKey{}).([]api.ChangedFile); gentle {
		i := slices.IndexFunc(seen, func(s api.ChangedFile) bool { return s.Path == f.path })
		if i < 0 {
			return a.untouched(*f)
		}
		f.replaces = seen[i].Hash
		err := a.asSeen(seen[i])
		return err == nil, err
	}
	edit, err := a.edited(f.path)
	if err != nil || edit == "" {
		return err == nil, err
	}
	say, overwrites := ctx.Value(overwriteKey{}).(rpc.Progress)
	if !overwrites {
		return false, nil
	}
	if say != nil {
		say("Replacing what somebody has changed by hand in " + f.path)
	}
	f.replaces = edit
	return true, nil
}

// checkWritten is check for the pages: it says whether a difference is one of the version or
// of somebody.
func (a *Agent) checkWritten(f file) (string, error) {
	wrong, err := a.check(f)
	if err != nil || wrong == "" || !fromTemplate(f.path) {
		return wrong, err
	}
	if ok, err := a.exists(f.path); err != nil || !ok {
		return wrong, err
	}
	present, err := os.ReadFile(a.at(f.path))
	if err != nil || bytes.Equal(present, f.data) {
		return wrong, err
	}
	if same, err := a.untouched(f); err != nil || !same {
		return wrong, err
	}
	return f.path + " is still that of an earlier version of the panel", nil
}
