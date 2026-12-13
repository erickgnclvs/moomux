//go:build !darwin && !linux

package codexserver

import "errors"

func peerPID(int) (int, error) {
	return 0, errors.New("cannot verify the Codex server process")
}
