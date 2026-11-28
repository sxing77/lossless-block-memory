package vault

import (
	"fmt"
	"os"
	"path/filepath"
)

const skillTemplate = `---
name: lossless-block-memory
description: Universal lossless external memory & task handoff via lbm CLI (cross-tool, zero-loss recall, verifiable provenance).
---

# Lossless Block Memory (lbm) Agent Protocol

This workspace uses **lbm** for lossless external memory, pinned specs, and cross-agent task handoff.

## Core Workflow (Minimal & Low-Friction)

1. **Start every new session with ` + "`lbm brief`" + `**:
   - Run ` + "`lbm brief`" + ` (or ` + "`lbm brief --project-only`" + ` for team-isolated projects) to load active pinned rules, progress, and the Memory Map.
2. **Search before guessing past facts**:
   - When the user mentions past decisions, people, books, tables, files, or rules visible in the Memory Map, run ` + "`lbm search \"<keywords>\"`" + ` (use ` + "`--speaker`" + `, ` + "`--type`" + `, ` + "`--tag`" + `, ` + "`--filter`" + ` as needed).
   - If the first search returns too few results (e.g. synonyms like "5万" vs "五万"), broaden or rephrase the query and search again.
   - Use ` + "`lbm tree`" + ` to inspect the folder/book/session structure at a glance.
3. **Recall exact lossless context on demand**:
   - Run ` + "`lbm recall <ref_id...> --around 3`" + ` to fetch exact verbatim content plus neighboring context without bloating the window.
4. **Reason freely, cite cleanly**:
   - Feel free to reason, connect clues, and suggest next steps.
   - Whenever you cite verbatim facts/data retrieved from ` + "`lbm`" + `, include the ` + "`ref_id`" + ` (or original file path) inline so ` + "`lbm verify`" + ` can deterministically verify citations.
   - Your own inferences and recommendations do not need a ` + "`ref_id`" + `.
5. **Keep sessions lean & hand off cleanly**:
   - For bulky command output, pipe through ` + "`<cmd> | lbm stash --tag log`" + `.
   - For batch work, use ` + "`lbm ledger next --limit 15 --with-content`" + ` and ` + "`lbm ledger done <task_id> ...`" + `.
   - When a durable new rule, terminology choice, or preference emerges, save it via ` + "`lbm pin add`" + ` or ` + "`lbm ledger decision`" + `.
`

const agentsTemplate = `# Agent Memory & Handoff Guide

This project uses **lbm** (Lossless Block Memory) stored in ` + "`.lbm/`" + `.

- At the start of a session, run: ` + "`lbm brief`" + ` (add ` + "`--project-only`" + ` if working in team-only mode).
- To browse archived structure: ` + "`lbm tree`" + `
- To search past context/files/decisions: ` + "`lbm search \"<query>\"`" + `
- To recall exact lossless text with surrounding context: ` + "`lbm recall <ref_id> --around 3`" + `
- To continue batch work across agents (Codex / OpenCode / Antigravity / etc.): ` + "`lbm ledger next --limit 15 --with-content`" + `
- To verify cited ` + "`ref_id`" + `s in a final report: ` + "`lbm verify <report.md>`" + `

Full protocol: see ` + "`.lbm/SKILL.md`" + `.
`

// WriteTemplates writes .lbm/SKILL.md and (if absent) <workDir>/AGENTS.md.
func WriteTemplates(v *Vault) error {
	skillPath := filepath.Join(v.RootDir, "SKILL.md")
	if err := os.WriteFile(skillPath, []byte(skillTemplate), 0o644); err != nil {
		return fmt.Errorf("write SKILL.md: %w", err)
	}
	if v.Scope == "project" && v.WorkDir != "" {
		agentsPath := filepath.Join(v.WorkDir, "AGENTS.md")
		if _, err := os.Stat(agentsPath); os.IsNotExist(err) {
			if err := os.WriteFile(agentsPath, []byte(agentsTemplate), 0o644); err != nil {
				return fmt.Errorf("write AGENTS.md: %w", err)
			}
		}
	}
	return nil
}
