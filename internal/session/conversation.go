package session

import (
	"fmt"
	"path/filepath"
	"slices"
)

// BindConversation accepts only a native hook from this launch generation.
// It uses the store's atomic edit, not the lifecycle lock: the launching core
// may still hold that lock while a synchronous SessionStart hook runs.
func (s *Store) BindConversation(id, agent, generation, conversationID string, workspaces []string) error {
	if generation == "" || conversationID == "" {
		return fmt.Errorf("missing conversation binding identity")
	}
	var refused error
	_, err := s.Update(id, func(sess *Session) {
		ref := sess.Conversation
		if ref == nil || ref.Agent != agent || sess.AgentName() != agent || ref.Generation != generation {
			refused = fmt.Errorf("stale or mismatched conversation binding")
			return
		}
		matches := false
		for _, cwd := range workspaces {
			if cwd == sess.WorktreePath {
				matches = true
				break
			}
			a, ea := filepath.EvalSymlinks(cwd)
			b, eb := filepath.EvalSymlinks(sess.WorktreePath)
			matches = matches || ea == nil && eb == nil && a == b
		}
		if !matches || slices.Contains(ref.Before, conversationID) || ref.ID != "" && ref.ID != conversationID {
			refused = fmt.Errorf("conversation binding does not match this launch")
			return
		}
		copy := *ref
		copy.ID, copy.Before = conversationID, nil
		sess.Conversation = &copy
	})
	if err != nil {
		return err
	}
	return refused
}
