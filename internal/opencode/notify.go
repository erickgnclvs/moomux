package opencode

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"slices"
)

// Notify adds text to an OpenCode v2 session as a synthetic message: one the
// model reads but the user didn't type. An idle session starts on it, and a
// busy one takes it before its next model call. The message ID comes from the
// text, and OpenCode adds an ID only once, so a retry after a lost answer
// can't deliver the same notice twice.
func Notify(ctx context.Context, dir, sessionID, text string) error {
	version, err := exec.CommandContext(ctx, "opencode", "--version").Output()
	if err != nil {
		return err
	}
	if IsV1(string(version)) {
		return errors.New("OpenCode v1 can't take messages; upgrade to v2")
	}
	body, err := json.Marshal(map[string]string{
		"id":   fmt.Sprintf("msg_%x", sha256.Sum256([]byte(sessionID+"\x00"+text)))[:30],
		"text": text, "description": "Moomux message", "delivery": "steer",
	})
	if err != nil {
		return err
	}
	_, err = cli{ctx: ctx, dir: dir}.run("api", "session.synthetic", "--param", "sessionID="+sessionID, "--data", string(body))
	return err
}

// Runs reports whether one of pids is a command that session is running now,
// by the server's own record. dir is the folder the session started in.
func Runs(ctx context.Context, dir, sessionID string, pids []int) bool {
	out, err := cli{ctx: ctx, dir: dir}.run("api", "get", "/api/shell?"+url.Values{"location[directory]": {dir}}.Encode())
	if err != nil {
		return false
	}
	var running struct {
		Data []struct {
			PID      int `json:"pid"`
			Metadata struct {
				SessionID string `json:"sessionID"`
			} `json:"metadata"`
		} `json:"data"`
	}
	if json.Unmarshal(out, &running) != nil {
		return false
	}
	for _, shell := range running.Data {
		if shell.Metadata.SessionID == sessionID && slices.Contains(pids, shell.PID) {
			return true
		}
	}
	return false
}
