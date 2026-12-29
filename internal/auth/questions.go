package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
)

// questions are the challenges for the sign-in with a passkey. Everybody can ask for one, so none is
// kept: it is signed, and has the time at which it ends. Only the ones that were answered are
// remembered until then, so that no answer counts twice. A restart of the panel makes another key, and
// with that ends them all.
type questions struct {
	key []byte

	mu       sync.Mutex
	answered map[string]time.Time // when they end
}

const (
	questionNonce = 16
	questionBytes = questionNonce + 8 + sha256.Size
)

func newQuestions() *questions {
	q := &questions{key: make([]byte, sha256.Size), answered: map[string]time.Time{}}
	_, _ = rand.Read(q.key) // it never fails
	return q
}

// ask returns a new one.
func (q *questions) ask(now time.Time) protocol.URLEncodedBase64 {
	said := make([]byte, questionNonce, questionBytes)
	_, _ = rand.Read(said)
	said = binary.BigEndian.AppendUint64(said, uint64(now.Add(challengeLife).Unix()))
	return append(said, q.sum(said)...)
}

func (q *questions) sum(said []byte) []byte {
	sum := hmac.New(sha256.New, q.key)
	sum.Write(said)
	return sum.Sum(nil)
}

// take returns the question that an answer names, or false if there was no such question, or its time
// is over, or it has an answer already. If the answer is worth nothing, giveBack has to follow:
// otherwise anybody could fill the memory with answers.
func (q *questions) take(id string, now time.Time) (protocol.URLEncodedBase64, bool) {
	question, err := base64.RawURLEncoding.Strict().DecodeString(id)
	if err != nil || len(question) != questionBytes {
		return nil, false
	}
	said, sum := question[:questionNonce+8], question[questionNonce+8:]
	ends := time.Unix(int64(binary.BigEndian.Uint64(said[questionNonce:])), 0)
	if !hmac.Equal(sum, q.sum(said)) || !now.Before(ends) {
		return nil, false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for old, over := range q.answered {
		if !now.Before(over) {
			delete(q.answered, old)
		}
	}
	if _, known := q.answered[id]; known {
		return nil, false
	}
	q.answered[id] = ends
	return question, true
}

func (q *questions) giveBack(id string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.answered, id)
}
