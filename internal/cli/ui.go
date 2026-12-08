package cli

import (
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"runtime"
	"strconv"
	"strings"

	"github.com/lossless-block-memory/lbm/internal/index"
	"github.com/lossless-block-memory/lbm/internal/model"
	"github.com/lossless-block-memory/lbm/internal/pack"
	"github.com/lossless-block-memory/lbm/internal/vault"
)

//go:embed ui_index.html
var uiAssets embed.FS

func cmdUI(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("ui", flag.ContinueOnError)
	var cf commonFlags
	var port int
	var noOpen bool
	bindCommonFlags(fs, &cf)
	fs.IntVar(&port, "port", 3789, "Localhost port to bind (strictly 127.0.0.1)")
	fs.BoolVar(&noOpen, "no-open", false, "Do not automatically open the browser")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}

	var explicitV *vault.Vault
	if cf.vaultPath != "" {
		v, err := resolveFromCommon(cf)
		if err != nil {
			return err
		}
		explicitV = v
	}

	mux := newUIHandler(explicitV, cf.scope)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w (try --port <other>)", addr, err)
	}
	url := "http://" + ln.Addr().String()
	fmt.Fprintf(stdout, "LBM Memory UI running locally at %s (127.0.0.1 only, press Ctrl+C to stop)\n", url)
	if !noOpen {
		openBrowser(url)
	}
	return http.Serve(ln, mux)
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("cmd", "/c", "start", "", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}

// newUIHandler constructs the local-only HTTP mux for `lbm ui` (also unit-tested directly via httptest).
func newUIHandler(explicitV *vault.Vault, scope string) *http.ServeMux {
	mux := http.NewServeMux()

	resolveVaults := func(vaultFilter string) []vault.NamedVault {
		if explicitV != nil {
			return []vault.NamedVault{{Alias: explicitV.Scope, Vault: explicitV}}
		}
		if vaultFilter != "" && vaultFilter != "all" {
			if v, err := vault.ResolveVault(vaultFilter, "", ""); err == nil {
				return []vault.NamedVault{{Alias: vaultFilter, Vault: v}}
			}
		}
		return resolveReadVaults(scope)
	}

	resolveTargetVault := func(vaultName string) (*vault.Vault, error) {
		if explicitV != nil {
			return explicitV, nil
		}
		if vaultName != "" && vaultName != "all" {
			return vault.ResolveVault(vaultName, "", "")
		}
		vs := resolveReadVaults(scope)
		if len(vs) > 0 {
			return vs[0].Vault, nil
		}
		return vault.OpenGlobal()
	}

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		data, err := uiAssets.ReadFile("ui_index.html")
		if err != nil {
			http.Error(w, "ui asset missing", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(data)
	})

	mux.HandleFunc("/api/stats", func(w http.ResponseWriter, r *http.Request) {
		vs := resolveVaults(r.URL.Query().Get("vault"))
		var reports []vaultStatsReport
		for _, nv := range vs {
			if rep, err := collectVaultStats(nv.Vault); err == nil {
				rep.Scope = nv.Alias
				reports = append(reports, rep)
			}
		}
		writeHTTPJSON(w, map[string]any{
			"version": Version,
			"vaults":  reports,
		})
	})

	mux.HandleFunc("/api/search", func(w http.ResponseWriter, r *http.Request) {
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		ns := strings.TrimSpace(r.URL.Query().Get("ns"))
		vf := strings.TrimSpace(r.URL.Query().Get("vault"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 || limit > 200 {
			limit = 50
		}
		vs := resolveVaults(vf)
		if len(vs) == 0 {
			writeHTTPJSON(w, index.SearchResult{})
			return
		}
		res, err := index.SearchFederated(vs, index.SearchOptions{
			Query:     q,
			Namespace: ns,
			Limit:     limit,
			Clustered: false,
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeHTTPJSON(w, res)
	})

	mux.HandleFunc("/api/recall", func(w http.ResponseWriter, r *http.Request) {
		refID := strings.TrimSpace(r.URL.Query().Get("ref"))
		if refID == "" {
			http.Error(w, "missing ref parameter", http.StatusBadRequest)
			return
		}
		vs := resolveVaults(r.URL.Query().Get("vault"))
		for _, nv := range vs {
			if res, err := index.Recall(nv.Vault, []string{refID}, 0, true); err == nil {
				writeHTTPJSON(w, map[string]any{"vault": nv.Alias, "result": res})
				return
			}
		}
		http.Error(w, "ref_id not found", http.StatusNotFound)
	})

	mux.HandleFunc("/api/note", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST required", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			Text  string `json:"text"`
			NS    string `json:"ns"`
			Vault string `json:"vault"`
			Tags  string `json:"tags"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		text := strings.TrimSpace(body.Text)
		if text == "" {
			http.Error(w, "text is required", http.StatusBadRequest)
			return
		}
		cleaned, err := checkSecretGuard(text, false, true)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ns := body.NS
		if ns == "" {
			ns = vault.NSNotes
		}
		cleanNS, err := vault.NormalizeNamespace(ns, "note")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		v, err := resolveTargetVault(body.Vault)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		rec := model.Record{
			RefID:         genRefID("c"),
			Namespace:     cleanNS,
			TS:            model.NowUnix(),
			SourceType:    "note",
			ExtractMethod: "native",
			ExtractConf:   1.0,
			Status:        "ok",
			Tags:          splitCSV(body.Tags),
			Content:       cleaned,
			ContentSHA256: pack.ComputeContentSHA256(cleaned),
		}
		hotPath, startIdx, err := pack.AppendHotWithOffset(v.RootDir, v.Config.DeviceID, []model.Record{rec})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_ = index.AppendHotRecords(v, "hot/"+strings.ReplaceAll(hotPath[strings.LastIndexAny(hotPath, `/\`)+1:], `\`, `/`), startIdx, []model.Record{rec})
		triggerAsyncSeal(v)
		writeHTTPJSON(w, map[string]any{"ok": true, "ref_id": rec.RefID, "namespace": cleanNS})
	})

	mux.HandleFunc("/api/forget", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST required", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			RefID string `json:"ref_id"`
			Vault string `json:"vault"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.RefID) == "" {
			http.Error(w, "ref_id is required", http.StatusBadRequest)
			return
		}
		v, err := resolveTargetVault(body.Vault)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if err := vault.AppendTombstones(v, []vault.TombstoneEvent{{
			TS:     model.NowUnix(),
			Op:     "forget",
			RefID:  strings.TrimSpace(body.RefID),
			Reason: "ui forget",
		}}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = index.Rebuild(v)
		writeHTTPJSON(w, map[string]any{"ok": true, "forgotten": body.RefID})
	})

	mux.HandleFunc("/api/move", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST required", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			RefID string `json:"ref_id"`
			To    string `json:"to"`
			Vault string `json:"vault"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.RefID) == "" || strings.TrimSpace(body.To) == "" {
			http.Error(w, "ref_id and to are required", http.StatusBadRequest)
			return
		}
		srcV, err := resolveTargetVault(body.Vault)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var buf strings.Builder
		if err := cmdMove([]string{"--vault", srcV.RootDir, "--to", body.To, body.RefID}, &buf); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeHTTPJSON(w, map[string]any{"ok": true, "message": strings.TrimSpace(buf.String())})
	})

	return mux
}

func writeHTTPJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}
