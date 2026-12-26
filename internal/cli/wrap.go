package cli

import (
	"bytes"
	"encoding/base64"
	"flag"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"

	"github.com/lossless-block-memory/lbm/internal/guard"
	"github.com/lossless-block-memory/lbm/internal/index"
	"github.com/lossless-block-memory/lbm/internal/model"
	"github.com/lossless-block-memory/lbm/internal/pack"
)

// cmdWrap executes an underlying shell command transparently:
//   - If combined output <= threshold bytes: passes stdout/stderr through untouched with exact exit code.
//   - If combined output > threshold bytes: losslessly stores full output into lbm (fast incremental index)
//     and prints compact head/tail preview + ref_id with exact exit code.
func cmdWrap(args []string, stdout, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet("wrap", flag.ContinueOnError)
	var cf commonFlags
	var threshold int
	var headLines, tailLines int
	var b64Cmd, shellName, tags string
	bindCommonFlags(fs, &cf)
	fs.IntVar(&threshold, "threshold", 4096, "Byte threshold above which output is offloaded to lossless storage")
	fs.IntVar(&headLines, "head", 12, "Head lines to show when offloaded")
	fs.IntVar(&tailLines, "tail", 10, "Tail lines to show when offloaded")
	fs.StringVar(&b64Cmd, "b64", "", "Base64-encoded command line (avoids shell quoting corruption)")
	fs.StringVar(&shellName, "shell", "", "Shell to execute with (powershell|sh; defaults to OS native)")
	fs.StringVar(&tags, "tag", "cmd-output", "Tags for offloaded output")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return 2, err
	}

	var cmdLine string
	if b64Cmd != "" {
		raw, err := base64.StdEncoding.DecodeString(b64Cmd)
		if err != nil {
			return 2, fmt.Errorf("decode --b64 command: %w", err)
		}
		cmdLine = string(raw)
	} else if fs.NArg() > 0 {
		cmdLine = strings.Join(fs.Args(), " ")
	} else {
		return 2, fmt.Errorf("usage: lbm wrap [--threshold 4096] [--b64 <base64> | -- <command>]")
	}

	if shellName == "" {
		if runtime.GOOS == "windows" {
			shellName = "powershell"
		} else {
			shellName = "sh"
		}
	}

	var cmd *exec.Cmd
	switch strings.ToLower(shellName) {
	case "powershell", "pwsh":
		cmd = exec.Command("powershell", "-NoProfile", "-Command", cmdLine)
	case "cmd":
		cmd = exec.Command("cmd", "/c", cmdLine)
	default:
		cmd = exec.Command("sh", "-c", cmdLine)
	}

	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf

	runErr := cmd.Run()
	exitCode := 0
	if runErr != nil {
		if ee, ok := runErr.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else {
			return 1, runErr
		}
	}

	totalLen := outBuf.Len() + errBuf.Len()
	if totalLen <= threshold || !utf8.Valid(outBuf.Bytes()) || !utf8.Valid(errBuf.Bytes()) {
		// Completely transparent passthrough!
		if outBuf.Len() > 0 {
			_, _ = stdout.Write(outBuf.Bytes())
		}
		if errBuf.Len() > 0 {
			_, _ = stderr.Write(errBuf.Bytes())
		}
		return exitCode, nil
	}

	// Exceeds threshold -> offload losslessly to lbm!
	v, err := resolveFromCommon(cf)
	if err != nil {
		// Graceful fallback: if vault unavailable, never break the command — pass output through!
		if outBuf.Len() > 0 {
			_, _ = stdout.Write(outBuf.Bytes())
		}
		if errBuf.Len() > 0 {
			_, _ = stderr.Write(errBuf.Bytes())
		}
		return exitCode, nil
	}

	var combined strings.Builder
	combined.WriteString("$ ")
	combined.WriteString(cmdLine)
	combined.WriteString("\n")
	if outBuf.Len() > 0 {
		combined.Write(outBuf.Bytes())
	}
	if errBuf.Len() > 0 {
		if outBuf.Len() > 0 && !strings.HasSuffix(outBuf.String(), "\n") {
			combined.WriteByte('\n')
		}
		combined.WriteString("--- STDERR ---\n")
		combined.Write(errBuf.Bytes())
	}

	safeText, _ := guard.Redact(combined.String())
	rawOut := strings.TrimRight(strings.ReplaceAll(safeText, "\r\n", "\n"), "\n")
	lines := strings.Split(rawOut, "\n")

	refID := genRefID("st")
	cmdPreview := cmdLine
	if len([]rune(cmdPreview)) > 80 {
		cmdPreview = string([]rune(cmdPreview)[:80]) + "..."
	}
	rec := model.Record{
		RefID:         refID,
		Namespace:     "stash",
		TS:            model.NowUnix(),
		SourceType:    "stash",
		ExtractMethod: "native",
		ExtractConf:   1.0,
		Status:        "ok",
		SessionID:     "auto-wrap",
		Tags:          splitCSV(tags),
		Summary:       fmt.Sprintf("Auto-stashed (%d lines, %d bytes, exit=%d): %s", len(lines), totalLen, exitCode, cmdPreview),
		Content:       safeText,
	}

	if hotPath, startIdx, err := pack.AppendHotWithOffset(v.RootDir, v.Config.DeviceID, []model.Record{rec}); err == nil {
		hotRel := filepath.ToSlash(filepath.Join("hot", filepath.Base(hotPath)))
		_ = index.AppendHotRecords(v, hotRel, startIdx, []model.Record{rec})
		triggerAsyncSeal(v)
	} else {
		// No record was saved. Preserve the command streams and exit status.
		_, _ = stdout.Write(outBuf.Bytes())
		_, _ = stderr.Write(errBuf.Bytes())
		return exitCode, nil
	}

	// Print compact head/tail summary instead of flooding context window
	fmt.Fprintf(stdout, "[LBM AUTO-STASHED] ref_id=%s (%d lines, %.1f KB -> offloaded losslessly; exit=%d)\n",
		refID, len(lines), float64(totalLen)/1024.0, exitCode)
	fmt.Fprintf(stdout, "To inspect: `lbm recall %s --match \"<keyword>\"` or `--lines 1-60` (full: `lbm recall %s`)\n", refID, refID)
	fmt.Fprintln(stdout, "--- preview ---")
	if len(lines) <= headLines+tailLines {
		fmt.Fprintln(stdout, rawOut)
	} else {
		for i := 0; i < headLines && i < len(lines); i++ {
			fmt.Fprintln(stdout, lines[i])
		}
		fmt.Fprintf(stdout, "... (%d lines omitted, saved losslessly in %s) ...\n", len(lines)-headLines-tailLines, refID)
		for i := len(lines) - tailLines; i < len(lines); i++ {
			if i >= 0 {
				fmt.Fprintln(stdout, lines[i])
			}
		}
	}
	return exitCode, nil
}
