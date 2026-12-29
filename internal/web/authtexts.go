package web

import (
	"errors"

	"github.com/robsonek/simple-panel/internal/auth"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// authTexts has what the pages say for the errors of package auth that are for people. The errors themselves stay English,
// because root reads some of them in his terminal, and a test compares both. None says which of a login, a password and a code
// was wrong: auth does not tell.
var authTexts = []struct {
	err  error
	text texts.Text
}{
	{auth.ErrPasskeyExpired, texts.Of("common.passkey_expired")},
	{auth.ErrPasskeyCount, texts.Of("common.passkey_counts")},
	{auth.ErrPasskeysBusy, texts.Of("common.passkeys_busy")},
	{auth.ErrPasskeyFormat, texts.Of("common.passkey_format")},
	{auth.ErrPasskeyLabel, texts.Of("common.passkey_name")},
	{auth.ErrPasskeyName, texts.Of("common.passkey_name_taken")},
	{auth.ErrPasskeyKnown, texts.Of("common.passkey_known")},
	{auth.ErrTooManyPasskeys, texts.Of("common.passkeys_full")},
	{auth.ErrPasswordLength, texts.Of("common.password_length")},
	{auth.ErrInvalidLogin, texts.Of("setup.login_rule")},
	{auth.ErrLoginTaken, texts.Of("setup.login_taken")},
	{auth.ErrSetupCode, texts.Of("setup.code_wrong")},
}

// aboutAuth is the text for an error of authTexts. Any other one is shown in its own words, so only errors that are for people
// may get here.
func aboutAuth(err error) texts.Text {
	for _, known := range authTexts {
		if errors.Is(err, known.err) {
			return known.text
		}
	}
	return texts.OnlyEnglish(sentence(err))
}
