package index

import (
	"fmt"
	"sort"
	"strings"

	"github.com/lossless-block-memory/lbm/internal/vault"
)

type TreeNode struct {
	Name       string               `json:"name"`
	Count      int                  `json:"count"`
	Unreadable int                  `json:"unreadable,omitempty"`
	Children   map[string]*TreeNode `json:"children,omitempty"`
}

// BuildTree constructs a filesystem-like hierarchical overview of vault contents (inspired by OpenViking).
func BuildTree(v *vault.Vault, prefix string, maxDepth int) (*TreeNode, error) {
	db, err := EnsureIndex(v)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	if maxDepth <= 0 {
		maxDepth = 3
	}

	root := &TreeNode{
		Name:     v.Config.Name,
		Children: make(map[string]*TreeNode),
	}
	if root.Name == "" {
		root.Name = v.Scope
	}

	rows, err := db.Query(`SELECT source_type, session_id, source_path, status FROM chunks`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	normPrefix := strings.Trim(strings.ReplaceAll(prefix, "\\", "/"), "/")

	for rows.Next() {
		var stype, sid, spath, status string
		if err := rows.Scan(&stype, &sid, &spath, &status); err != nil {
			return nil, err
		}
		if stype == "" {
			stype = "misc"
		}
		logical := buildLogicalPath(stype, sid, spath)
		if normPrefix != "" && !strings.HasPrefix(logical, normPrefix) {
			continue
		}
		parts := strings.Split(logical, "/")
		if len(parts) > maxDepth {
			parts = parts[:maxDepth]
		}
		cur := root
		cur.Count++
		if status == "unreadable" {
			cur.Unreadable++
		}
		for _, p := range parts {
			if p == "" {
				continue
			}
			if cur.Children == nil {
				cur.Children = make(map[string]*TreeNode)
			}
			child, ok := cur.Children[p]
			if !ok {
				child = &TreeNode{Name: p}
				cur.Children[p] = child
			}
			child.Count++
			if status == "unreadable" {
				child.Unreadable++
			}
			cur = child
		}
	}
	return root, rows.Err()
}

func buildLogicalPath(stype, sid, spath string) string {
	if spath != "" && !strings.HasPrefix(spath, "ledger/") && !strings.HasPrefix(spath, "pins/") {
		clean := strings.ReplaceAll(spath, "\\", "/")
		// Trim drive letter like D:/ for tidy display
		if len(clean) >= 3 && clean[1] == ':' && clean[2] == '/' {
			clean = clean[3:]
		}
		clean = strings.TrimLeft(clean, "/")
		if clean != "" {
			return stype + "/" + clean
		}
	}
	if sid != "" {
		return stype + "/" + strings.Trim(strings.ReplaceAll(sid, "\\", "/"), "/")
	}
	return stype
}

// RenderTree renders a TreeNode into a compact text tree for LLMs and humans.
func RenderTree(root *TreeNode) string {
	var b strings.Builder
	label := fmt.Sprintf("%s/ (%d items", root.Name, root.Count)
	if root.Unreadable > 0 {
		label += fmt.Sprintf(", %d unreadable", root.Unreadable)
	}
	label += ")\n"
	b.WriteString(label)
	renderChildren(&b, root, "")
	return b.String()
}

func renderChildren(b *strings.Builder, node *TreeNode, indent string) {
	if len(node.Children) == 0 {
		return
	}
	names := make([]string, 0, len(node.Children))
	for k := range node.Children {
		names = append(names, k)
	}
	sort.Strings(names)
	for i, name := range names {
		child := node.Children[name]
		isLast := i == len(names)-1
		connector := "├── "
		nextIndent := indent + "│   "
		if isLast {
			connector = "└── "
			nextIndent = indent + "    "
		}
		extra := ""
		if child.Unreadable > 0 {
			extra = fmt.Sprintf(", %d unreadable", child.Unreadable)
		}
		fmt.Fprintf(b, "%s%s%s (%d%s)\n", indent, connector, child.Name, child.Count, extra)
		renderChildren(b, child, nextIndent)
	}
}
