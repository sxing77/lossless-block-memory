package vault

import (
	"fmt"
	"strings"
)

const (
	NSChat  = "chat"
	NSStash = "stash"
	NSNotes = "notes"
	NSKB    = "kb"
)

var ValidNamespaces = []string{NSChat, NSStash, NSNotes, NSKB}

// NormalizeNamespace validates an explicit namespace or infers one automatically from sourceType.
// Strict 4-drawer enum prevents weaker models from inventing random fragmented directories.
func NormalizeNamespace(ns, sourceType string) (string, error) {
	clean := strings.ToLower(strings.TrimSpace(ns))
	if clean != "" {
		switch clean {
		case NSChat, NSStash, NSNotes, NSKB:
			return clean, nil
		case "note":
			return NSNotes, nil
		case "doc", "book", "table":
			return NSKB, nil
		default:
			return "", fmt.Errorf("invalid namespace %q (allowed: chat, stash, notes, kb)", ns)
		}
	}
	return InferNamespace(sourceType), nil
}

// InferNamespace maps a record's sourceType into one of the 4 fixed drawers.
func InferNamespace(sourceType string) string {
	switch strings.ToLower(strings.TrimSpace(sourceType)) {
	case "chat":
		return NSChat
	case "stash":
		return NSStash
	case "note", "notes", "decision":
		return NSNotes
	default:
		return NSKB
	}
}
