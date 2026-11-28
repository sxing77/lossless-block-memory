package cli

import (
	"flag"
	"strings"
)

// parseFlagsFlexible allows flags to appear before OR after positional arguments
// (e.g., `lbm recall c_1 c_2 --around 3` and `lbm search "报销" --speaker 成员甲`),
// and treats Markdown bullet strings like "- 新增口径..." as positional arguments
// instead of failing with "flag provided but not defined".
func parseFlagsFlexible(fs *flag.FlagSet, args []string) error {
	known := make(map[string]bool)
	isBool := make(map[string]bool)
	fs.VisitAll(func(f *flag.Flag) {
		known[f.Name] = true
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			isBool[f.Name] = true
		}
	})

	var flagArgs []string
	var posArgs []string

	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			posArgs = append(posArgs, args[i+1:]...)
			break
		}
		// Treat bare "-" or Markdown bullet "- ..." as positional text
		if a == "-" || strings.HasPrefix(a, "- ") {
			posArgs = append(posArgs, a)
			continue
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			name := strings.TrimLeft(a, "-")
			hasEq := false
			if eq := strings.IndexByte(name, '='); eq >= 0 {
				name = name[:eq]
				hasEq = true
			}
			if known[name] {
				flagArgs = append(flagArgs, a)
				if !hasEq && !isBool[name] && i+1 < len(args) {
					i++
					flagArgs = append(flagArgs, args[i])
				}
				continue
			}
			// If it looks like a real unknown flag (no spaces, ASCII), let fs.Parse report the error
			if !strings.ContainsAny(a, " \t\n") {
				flagArgs = append(flagArgs, a)
				continue
			}
		}
		posArgs = append(posArgs, a)
	}

	reordered := append(flagArgs, "--")
	reordered = append(reordered, posArgs...)
	return fs.Parse(reordered)
}
