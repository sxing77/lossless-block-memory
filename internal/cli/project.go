package cli

import (
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/lossless-block-memory/lbm/internal/model"
	"github.com/lossless-block-memory/lbm/internal/vault"
)

func checkProjectFlag(fs *flag.FlagSet) error {
	var err error
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "project" {
			p := f.Value.String()
			if p == "" || strings.TrimSpace(p) != p || strings.ContainsAny(p, ",\r\n") {
				err = fmt.Errorf("expected one non-empty project label")
			}
		}
	})
	return err
}

func projectBrief(v *vault.Vault, project string, asJSON bool, out io.Writer) error {
	rows, err := vault.LoadAllLedgerEvents(v)
	if err != nil {
		return err
	}
	states := vault.Decisions(rows, model.NowUnix())
	keys := []string{"decisions", "preferences", "recent_status", "pending", "conflicts"}
	groups := map[string][]vault.DecisionView{}
	for _, k := range keys {
		groups[k] = []vault.DecisionView{}
	}
	for i := len(rows) - 1; i >= 0; i-- {
		d, ok := states[rows[i].Event.ID]
		if !ok || d.Project != project {
			continue
		}
		key := ""
		switch d.State {
		case "pending":
			key = "pending"
		case "conflict":
			key = "conflicts"
		case "active":
			switch d.Category {
			case "decision":
				key = "decisions"
			case "preference":
				key = "preferences"
			case "status":
				if len(groups["recent_status"]) < 5 {
					key = "recent_status"
				}
			}
		}
		if key != "" {
			groups[key] = append(groups[key], d)
		}
	}
	if asJSON {
		result := map[string]any{"project": project}
		for k, g := range groups {
			result[k] = g
		}
		return writeJSON(out, result)
	}
	fmt.Fprintf(out, "Project %s\n", project)
	for _, k := range keys {
		fmt.Fprintf(out, "\n## %s (%d)\n", k, len(groups[k]))
		for _, d := range groups[k] {
			fmt.Fprintf(out, "- [%s] %s (%s, %s, ts=%d)", d.ID, d.Summary, d.Source, d.State, d.TS)
			if len(d.RefIDs) > 0 {
				fmt.Fprintf(out, " evidence=%v", d.RefIDs)
			}
			if d.Conflicts != "" {
				fmt.Fprintf(out, " conflicts=%s", d.Conflicts)
			}
			if d.ExpiresAt > 0 {
				fmt.Fprintf(out, " expires=%d", d.ExpiresAt)
			}
			fmt.Fprintln(out)
		}
	}
	return nil
}
