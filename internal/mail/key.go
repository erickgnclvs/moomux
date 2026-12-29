package mail

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/erickgnclvs/moomux/internal/atomicfile"
)

// Key is what p's agent shows to prove that a command comes from its
// conversation. It is worth something only because it is handed to that
// conversation and nowhere else. It fits no other session or conversation,
// so a fork that inherits the text can't use it under its own ID.
func (s *Store) Key(p Party, conversation string) (string, error) {
	secret, err := s.secret()
	if err != nil {
		return "", err
	}
	h := hmac.New(sha256.New, secret)
	fmt.Fprintf(h, "%s\x00%s", partyKey(p), conversation)
	return fmt.Sprintf("%x", h.Sum(nil))[:24], nil
}

// HasKey reports whether key is p's for that conversation.
func (s *Store) HasKey(p Party, conversation, key string) bool {
	want, err := s.Key(p, conversation)
	return err == nil && hmac.Equal([]byte(want), []byte(key))
}

// secret is made on first use and kept beside the messages.
func (s *Store) secret() ([]byte, error) {
	unlock, err := atomicfile.Lock(s.lockPath("secret"))
	if err != nil {
		return nil, err
	}
	defer unlock()
	path := filepath.Join(s.Dir, "secret")
	secret, err := os.ReadFile(path)
	if err == nil && len(secret) != sha256.Size {
		return nil, errors.New("the message key secret is damaged; delete " + path)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return secret, err
	}
	secret = make([]byte, sha256.Size)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	return secret, atomicfile.Write(path, secret, 0o600)
}
