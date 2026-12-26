package vault

import (
	"fmt"
	"github.com/lossless-block-memory/lbm/internal/model"
	"strings"
)

type DecisionView struct {
	model.LedgerEvent
	State string `json:"decision_state"`
}

func UserConfirmed(e model.LedgerEvent) bool {
	return e.Confirmed && e.Source == "user" && (e.Agent == "" || e.Agent == "user" || e.Agent == "human")
}

func ValidateDecision(e model.LedgerEvent, all map[string]DecisionView) error {
	if strings.ContainsAny(e.Project, ",\r\n") || strings.TrimSpace(e.Project) != e.Project {
		return fmt.Errorf("invalid project")
	}
	switch e.Category {
	case "decision", "preference", "status":
	default:
		return fmt.Errorf("invalid category")
	}
	switch e.Source {
	case "user", "ai", "summary", "unknown":
	default:
		return fmt.Errorf("invalid source")
	}
	if e.Confirmed && !UserConfirmed(e) {
		return fmt.Errorf("confirmation requires --source user and no AI agent")
	}
	if e.ExpiresAt < 0 {
		return fmt.Errorf("invalid expiration")
	}
	if e.Revoke != "" && (e.ExpiresAt != 0 || !UserConfirmed(e)) {
		return fmt.Errorf("revocation requires permanent user confirmation")
	}
	count := 0
	for _, id := range []string{e.Supersedes, e.Revoke, e.Conflicts} {
		if id == "" {
			continue
		}
		count++
		t, ok := all[id]
		if !ok || id == e.ID || t.Project != e.Project || t.Category != e.Category || t.Revoke != "" {
			return fmt.Errorf("invalid or cross-project decision target %q", id)
		}
	}
	if count > 1 {
		return fmt.Errorf("choose one relationship")
	}
	return nil
}

func hasDistinct(ids []string) bool {
	for _, id := range ids[1:] {
		if id != ids[0] {
			return true
		}
	}
	return false
}

// Decisions derives the current view without rewriting events. No timestamp
// tie-breaker can resolve competing choices. Time only controls expiry.
func Decisions(events []LedgerFileEvent, now int64) map[string]DecisionView {
	all := map[string]DecisionView{}
	for _, row := range events {
		e := row.Event
		if e.Kind != "decision" {
			continue
		}
		if e.Category == "" {
			e.Category = "decision"
		}
		state := "pending"
		if e.Source == "" && !e.Confirmed && e.Project == "" && e.Agent == "" && e.Revoke == "" && e.Conflicts == "" && e.Topic == "" && e.ExpiresAt == 0 {
			state = "legacy"
		}
		if e.Source == "" {
			e.Source = "unknown"
		}
		if UserConfirmed(e) {
			state = "active"
		}
		all[e.ID] = DecisionView{e, state}
	}
	set := func(id, state string) { d := all[id]; d.State = state; all[id] = d }
	for id, d := range all {
		if ValidateDecision(d.LedgerEvent, all) != nil {
			set(id, "pending")
			continue
		}
		if d.Revoke != "" {
			set(id, "revocation")
		}
	}
	// Historical replacement edges survive expiration/revocation of the successor.
	replaced := map[string][]string{}
	revoked := map[string]bool{}
	for id, d := range all {
		if d.State == "revocation" {
			revoked[d.Revoke] = true
		}
		if (d.State == "active" || d.State == "legacy") && d.Supersedes != "" {
			replaced[d.Supersedes] = append(replaced[d.Supersedes], id)
		}
	}
	for id, d := range all {
		switch {
		case revoked[id]:
			set(id, "revoked")
		case len(replaced[id]) > 0:
			set(id, "superseded")
		case d.ExpiresAt > 0 && d.ExpiresAt <= now:
			set(id, "expired")
		}
	}
	groups := map[[3]string][]string{}
	live := func(id string) bool { s := all[id].State; return s == "active" || s == "conflict" }
	mark := func(ids []string) {
		var current []string
		for _, id := range ids {
			if live(id) {
				current = append(current, id)
			}
		}
		if len(current) > 1 && hasDistinct(current) {
			for _, id := range current {
				set(id, "conflict")
			}
		}
	}
	// Group surviving tips by ancestry. A replacement on one branch
	// cannot silently resolve an outstanding choice on another branch.
	tips := map[string][]string{}
	for id := range all {
		if !live(id) {
			continue
		}
		for ancestor := id; ancestor != ""; ancestor = all[ancestor].Supersedes {
			tips[ancestor] = append(tips[ancestor], id)
			if !UserConfirmed(all[ancestor].LedgerEvent) || ValidateDecision(all[ancestor].LedgerEvent, all) != nil {
				break
			}
			if len(tips[ancestor]) > 1 && tips[ancestor][len(tips[ancestor])-2] == id {
				break
			}
		}
	}
	for id, ids := range tips {
		mark(ids)
		d := all[id]
		if !UserConfirmed(d.LedgerEvent) || ValidateDecision(d.LedgerEvent, all) != nil {
			continue
		}
		if d.Topic != "" {
			k := [3]string{d.Project, d.Category, d.Topic}
			groups[k] = append(groups[k], ids...)
		}
		if d.Conflicts != "" {
			mark(append(append([]string{}, ids...), tips[d.Conflicts]...))
		}
	}
	for _, ids := range groups {
		mark(ids)
	}
	return all
}
