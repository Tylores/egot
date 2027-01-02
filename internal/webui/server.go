package webui

import (
	"archive/zip"
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Tylores/egot/internal/operator"
	"github.com/Tylores/egot/internal/registry"
)

//go:embed static/* static/vendor/* templates/*.html
var embeddedAssets embed.FS

// Marshal before committing the status so unsupported numbers never produce
// a successful response with an empty or partial payload.
func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		slog.Error("encode Workbench JSON", "error", err)
		status = http.StatusInternalServerError
		data = []byte(`{"error":"Could not encode Workbench response"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(append(data, '\n')); err != nil {
		slog.Debug("write Workbench JSON", "error", err)
	}
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// Options configures a Workbench server instance.
type Options struct {
	RepoRoot       string
	SSLDir         string
	MTLSAddr       string
	UIAddr         string
	SmartDSBaseURL string
	TrafficCap     int
	Operator       *operator.Service
	Registry       *registry.Registry
}

// Workbench bundles all embedded Go + HTMX workbench services and HTTP handlers.
type Workbench struct {
	opts     Options
	Traffic  *TrafficBuffer
	SmartDS  *SmartDSClient
	Configs  *ConfigStore
	Runs     *RunManager
	Explorer *ExplorerManager
	pages    map[string]*template.Template
	partials *template.Template
	mux      *http.ServeMux
}

// New constructs and wires a Workbench instance, parsing all embedded HTML templates.
func New(opts Options) (*Workbench, error) {
	if strings.TrimSpace(opts.RepoRoot) == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		opts.RepoRoot = wd
	}
	if strings.TrimSpace(opts.SSLDir) == "" {
		opts.SSLDir = filepath.Join(opts.RepoRoot, "ssl")
	}

	serverHost := opts.MTLSAddr
	if strings.HasPrefix(serverHost, ":") {
		serverHost = "localhost" + serverHost
	} else if serverHost == "" {
		serverHost = "localhost:8443"
	}
	serverURL := "https://" + serverHost

	traffic := NewTrafficBuffer(opts.TrafficCap)
	feedersDir := filepath.Join(opts.RepoRoot, "feeders")
	smartds := NewSmartDSClient(feedersDir, opts.SmartDSBaseURL)
	configs := NewConfigStore(opts.RepoRoot, opts.SSLDir, opts.Registry)

	resetFn := func() error {
		if opts.Operator != nil {
			return opts.Operator.ResetOperationalState(opts.SSLDir)
		}
		return nil
	}
	caPath := filepath.Join(opts.SSLDir, "ca.crt")
	runs := NewRunManager(opts.RepoRoot, serverURL, caPath, configs, resetFn)
	if opts.UIAddr != "" {
		runs.operatorURL = "http://" + opts.UIAddr
	}
	runs.SetTrafficBuffer(traffic)
	explorer := NewExplorerManager(opts.RepoRoot, configs)

	wb := &Workbench{
		opts:     opts,
		Traffic:  traffic,
		SmartDS:  smartds,
		Configs:  configs,
		Runs:     runs,
		Explorer: explorer,
		pages:    make(map[string]*template.Template),
	}

	if err := wb.parseTemplates(); err != nil {
		return nil, err
	}
	wb.registerRoutes()
	return wb, nil
}

// Handler returns the HTTP handler serving /ui/* and /ui/api/*.
func (wb *Workbench) Handler() http.Handler {
	return wb.mux
}

// NewHTTPServer builds a localhost HTTP server for the Workbench UI (with WriteTimeout=0
// so Server-Sent Events streams stay open cleanly).
func (wb *Workbench) NewHTTPServer() *http.Server {
	ctx, cancel := context.WithCancel(context.Background())
	srv := &http.Server{
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadTimeout:       30 * time.Second,
		Addr:              wb.opts.UIAddr,
		Handler:           wb.mux,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	srv.RegisterOnShutdown(cancel)
	srv.RegisterOnShutdown(wb.Runs.Close)
	srv.RegisterOnShutdown(wb.SmartDS.Close)
	return srv
}

func (wb *Workbench) parseTemplates() error {
	funcMap := template.FuncMap{
		"houseEditor": func(h HouseView) HouseView { h.MemberDERs = nil; return h },
		"toJSON": func(v any) (template.JS, error) {
			b, err := json.Marshal(v)
			return template.JS(b), err
		},
		"joinStrings": func(items []string, sep string) string {
			return strings.Join(items, sep)
		},
		"optional": optionalFloat,
		"optionalPct": func(v *float64) string {
			if v == nil {
				return "N/A"
			}
			return fmt.Sprintf("%.1f%%", 100*(*v))
		},
		"optionalSigned": func(v *float64, prec int) string {
			if v == nil {
				return "N/A"
			}
			return fmt.Sprintf("%+.*f", prec, *v)
		},
		"optionalInt": func(v *int) string {
			if v == nil {
				return "N/A"
			}
			return strconv.Itoa(*v)
		},
		"fmtFloat": func(v float64, prec int) string {
			return strconv.FormatFloat(v, 'f', prec, 64)
		},
		"fmtSigned": func(v float64, prec int) string {
			s := strconv.FormatFloat(v, 'f', prec, 64)
			if v > 0 {
				return "+" + s
			}
			return s
		},
		"fmtPct": func(ratio float64) string {
			return strconv.FormatFloat(ratio*100.0, 'f', 1, 64) + "%"
		},
		"shortHex": func(s string, n int) string {
			if len(s) <= n || n <= 0 {
				return s
			}
			return s[:n] + "…"
		},
		"humanBytes": humanBytes,
		"phaseBadge": func(phase string) string {
			switch phase {
			case PhaseRegistration:
				return ""
			case PhaseScheduling:
				return "badge-accent"
			case PhaseOperation:
				return "badge-warn"
			case PhaseVerify:
				return "badge-ok"
			case PhaseSettlement:
				return "badge-ok"
			default:
				return ""
			}
		},
		"statusBadge": func(code int) string {
			switch {
			case code >= 500:
				return "badge-danger"
			case code >= 400:
				return "badge-warn"
			case code >= 200 && code < 300:
				return "badge-ok"
			default:
				return ""
			}
		},
	}

	base, err := template.New("base").Funcs(funcMap).ParseFS(
		embeddedAssets,
		"templates/layout.html",
		"templates/partials.html",
	)
	if err != nil {
		return fmt.Errorf("parse base templates: %w", err)
	}
	wb.partials = base

	pageNames := []string{"feeders", "ders", "scenarios", "traffic", "runs", "compare", "explorer"}
	for _, name := range pageNames {
		cloned, err := base.Clone()
		if err != nil {
			return fmt.Errorf("clone base template for %s: %w", name, err)
		}
		source, err := embeddedAssets.ReadFile("templates/" + name + ".html")
		if err != nil {
			return err
		}
		// Add the revision to static editor forms before contextual escaping.
		if name == "feeders" || name == "ders" {
			field := []byte(`<input type="hidden" name="topology"`)
			source = bytes.ReplaceAll(source, field, append([]byte(`<input type="hidden" name="topology_revision" value="{{$.TopologyRevision}}">`), field...))
		}
		parsed, err := cloned.Parse(string(source))
		if err != nil {
			return fmt.Errorf("parse page template %s.html: %w", name, err)
		}
		wb.pages[name] = parsed
	}
	return nil
}

// Serialize the revision check with the complete read/modify/write, including
// graph extraction and certificate provisioning. Legacy programmatic clients
// without a revision still get a serialized merge against the latest file.
func (wb *Workbench) topologyEdit(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cs := wb.Configs
		cs.operations.Lock()
		defer cs.operations.Unlock()
		if cs.runReserved() {
			requestError(w, r, ErrRunAlreadyActive.Error(), http.StatusConflict)
			return
		}
		if !strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
			if err := r.ParseForm(); err != nil {
				requestError(w, r, "invalid form", 400)
				return
			}
			if !wb.checkRevision(w, r, r.FormValue("topology"), r.PostForm.Get("topology_revision")) {
				return
			}
		}
		next(w, r)
	}
}

func (wb *Workbench) checkRevision(w http.ResponseWriter, r *http.Request, path, revision string) bool {
	if revision == "" {
		revision = strings.Trim(r.Header.Get("If-Match"), "\"")
	}
	if revision == "" {
		return true
	}
	doc, _, err := wb.Configs.LoadTopology(path)
	if err != nil || doc.revision != revision {
		requestError(w, r, "Topology changed since this editor was opened. Reload the editor and reapply your changes.", http.StatusConflict)
		return false
	}
	return true
}

func (wb *Workbench) registerRoutes() {
	mux := http.NewServeMux()

	staticSub, _ := fs.Sub(embeddedAssets, "static")
	mux.Handle("GET /ui/static/", http.StripPrefix("/ui/static/", http.FileServer(http.FS(staticSub))))

	redirectRoot := func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/ui/feeders", http.StatusFound)
	}
	mux.HandleFunc("GET /{$}", redirectRoot)
	mux.HandleFunc("GET /ui", redirectRoot)
	mux.HandleFunc("GET /ui/{$}", redirectRoot)

	// Workbench Views
	mux.HandleFunc("GET /ui/feeders", wb.handleFeedersPage)
	mux.HandleFunc("GET /ui/ders", wb.handleDERsPage)
	mux.HandleFunc("GET /ui/scenarios", wb.handleScenariosPage)
	mux.HandleFunc("GET /ui/traffic", wb.handleTrafficPage)
	mux.HandleFunc("GET /ui/runs", wb.handleRunsPage)
	mux.HandleFunc("GET /ui/runs/{runID}", wb.handleRunsPage)
	mux.HandleFunc("GET /ui/compare", wb.handleComparePage)
	mux.HandleFunc("GET /ui/explorer", wb.handleExplorerPage)

	// HTMX Partials
	mux.HandleFunc("GET /ui/partials/traffic", wb.handleTrafficPartial)
	mux.HandleFunc("GET /ui/partials/smartds/browse", wb.handleSmartDSBrowsePartial)
	mux.HandleFunc("GET /ui/partials/smartds/jobs", wb.handleSmartDSJobsPartial)
	mux.HandleFunc("GET /ui/partials/smartds/guide", wb.handleSmartDSGuidePartial)
	mux.HandleFunc("GET /ui/partials/ders/profile-preview", wb.handleHouseProfilePreviewPartial)
	mux.HandleFunc("POST /ui/partials/ders/profile-preview", wb.handleHouseProfilePreviewPartial)

	// JSON, Form & SSE APIs
	mux.HandleFunc("GET /ui/api/feeders/graph", wb.handleFeederGraphAPI)
	mux.HandleFunc("GET /ui/api/feeders/bus", wb.handleBusInventory)
	mux.HandleFunc("POST /ui/api/smartds/download", wb.handleSmartDSDownload)

	mux.HandleFunc("POST /ui/api/ders/distribute", wb.topologyEdit(wb.handleDERDistribute))
	mux.HandleFunc("POST /ui/api/ders/upsert", wb.topologyEdit(wb.handleDERUpsert))
	mux.HandleFunc("POST /ui/api/ders/delete", wb.topologyEdit(wb.handleDERDelete))
	mux.HandleFunc("POST /ui/api/ders/regen-certs", wb.topologyEdit(wb.handleDERRegenCerts))
	mux.HandleFunc("GET /ui/api/ders/cert-progress", func(w http.ResponseWriter, r *http.Request) {
		done, total := wb.Configs.CertificateProgress()
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]int64{"done": done, "total": total})
	})
	mux.HandleFunc("POST /ui/api/ders/houses/upsert", wb.topologyEdit(wb.handleHouseUpsert))
	mux.HandleFunc("POST /ui/api/ders/houses/delete", wb.topologyEdit(wb.handleHouseDelete))
	mux.HandleFunc("POST /ui/api/ders/profile-preview", wb.handleHouseProfilePreviewAPI)

	mux.HandleFunc("POST /ui/api/scenarios/save", wb.handleScenarioSave)
	mux.HandleFunc("POST /ui/api/system/reset", wb.handleSystemReset)

	mux.HandleFunc("POST /ui/api/runs/start", wb.handleRunStart)
	mux.HandleFunc("POST /ui/api/runs/stop", wb.handleRunStop)
	mux.HandleFunc("GET /ui/api/runs/state", wb.handleRunState)
	mux.HandleFunc("GET /ui/api/runs/stream", wb.handleRunStreamSSE)
	mux.HandleFunc("GET /ui/api/runs/{runID}/steps.csv", wb.handleRunExportCSV)
	mux.HandleFunc("GET /ui/api/runs/{runID}/summary.json", wb.handleRunExportJSON)
	mux.HandleFunc("GET /ui/api/runs/{runID}/traffic_stats.json", wb.handleRunExportTrafficJSON)
	mux.HandleFunc("POST /ui/api/runs/{runID}/privacy/retry", wb.handlePrivacyRetry)
	mux.HandleFunc("GET /ui/api/runs/{runID}/inspector_snapshot.json", wb.handleInspectorExport)
	mux.HandleFunc("GET /ui/api/runs/{runID}/privacy_report.json", wb.handleRunExportPrivacyJSON)
	mux.HandleFunc("GET /ui/api/runs/{runID}/privacy_table.tex", wb.handleRunExportPrivacyTex)

	mux.HandleFunc("GET /ui/api/traffic/stream", wb.handleTrafficStreamSSE)
	mux.HandleFunc("POST /ui/api/traffic/clear", wb.handleTrafficClear)

	mux.HandleFunc("GET /ui/api/compare/export.csv", wb.handleCompareExportCSV)
	mux.HandleFunc("GET /ui/api/compare/figures.zip", wb.handleCompareExportFigures)

	mux.HandleFunc("GET /ui/api/explorer/schema", wb.handleExplorerSchemaAPI)
	mux.HandleFunc("POST /ui/api/explorer/run", wb.handleExplorerRunAPI)
	mux.HandleFunc("GET /ui/api/explorer/configs", wb.handleExplorerConfigsListAPI)
	mux.HandleFunc("POST /ui/api/explorer/configs/save", wb.handleExplorerConfigsSaveAPI)

	wb.mux = mux
}

// ---------------------------------------------------------------------------
// Page View Models & Render Helpers
// ---------------------------------------------------------------------------

type basePageData struct {
	Title           string
	MetaDescription string
	ActiveNav       string
	IsRunning       bool
	MTLSAddr        string
	UIAddr          string
	ClockSimulated  bool
	ClockISO        string
	FlashMessage    string
	FlashIsError    bool
}

func (wb *Workbench) newBaseData(r *http.Request, nav, title, desc string) basePageData {
	clkISO := time.Now().UTC().Format("15:04:05Z")
	clkSim := false
	if wb.opts.Operator != nil && wb.opts.Operator.Clock() != nil {
		clkISO = wb.opts.Operator.Clock().Now().UTC().Format("2006-01-02 15:04:05Z")
		clkSim = wb.opts.Operator.Clock().IsSimulated()
	}
	msg := r.URL.Query().Get("msg")
	errMsg := r.URL.Query().Get("err")
	isErr := false
	if errMsg != "" {
		msg = errMsg
		isErr = true
	}
	return basePageData{
		Title:           title,
		MetaDescription: desc,
		ActiveNav:       nav,
		IsRunning:       wb.Runs.IsRunning(),
		MTLSAddr:        wb.opts.MTLSAddr,
		UIAddr:          wb.opts.UIAddr,
		ClockSimulated:  clkSim,
		ClockISO:        clkISO,
		FlashMessage:    msg,
		FlashIsError:    isErr,
	}
}

func (wb *Workbench) renderPage(w http.ResponseWriter, page string, data any) {
	tmpl, ok := wb.pages[page]
	if !ok {
		http.Error(w, "unknown page template: "+page, http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "layout", data); err != nil {
		http.Error(w, fmt.Sprintf("render %s template: %v", page, err), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (wb *Workbench) renderPartial(w http.ResponseWriter, name string, data any) {
	var buf bytes.Buffer
	if err := wb.partials.ExecuteTemplate(&buf, name, data); err != nil {
		http.Error(w, fmt.Sprintf("render partial %s: %v", name, err), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

// Only fragment requests receive HTML. Escape messages from upstream
// services and subprocesses before putting them in the DOM.
func requestError(w http.ResponseWriter, r *http.Request, message string, status int) {
	if r.Header.Get("HX-Request") != "true" && !strings.HasPrefix(r.URL.Path, "/ui/partials/") && r.URL.Query().Get("format") != "html" {
		http.Error(w, message, status)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<div class="notice notice-warn request-error" role="alert">%s</div>`, template.HTMLEscapeString(message))
}

func redirectWithFlash(w http.ResponseWriter, r *http.Request, target, key, message string) {
	if key == "err" && r.Header.Get("HX-Request") == "true" {
		requestError(w, r, message, 400)
		return
	}
	u, err := url.Parse(target)
	if err != nil || u.Path == "" {
		u = &url.URL{Path: "/ui/feeders"}
	}
	q := u.Query()
	q.Del("msg")
	q.Del("err")
	if message != "" {
		q.Set(key, message)
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusSeeOther)
}

// ---------------------------------------------------------------------------
// 1. Network & Feeder Manager (/ui/feeders)
// ---------------------------------------------------------------------------

type smartdsJobsPartialData struct {
	Jobs      []DownloadJob
	HasActive bool
}

type feedersPageData struct {
	TopologyError string
	basePageData
	Feeders            []FeederEntry
	SelectedDSS        string
	SavedRuns          []RunMeta
	SelectedRunID      string
	TopologyRevision   string
	TopologyPath       string
	TopologyDoc        *TopologyDoc
	Graph              *FeederGraph
	GraphError         string
	SecondaryBusCount  int
	SuggestedNextDERID string
	JobsData           smartdsJobsPartialData
}

func (wb *Workbench) buildJobsPartialData() smartdsJobsPartialData {
	jobs := wb.SmartDS.GetJobs()
	active := false
	for _, j := range jobs {
		if j.Status == "running" {
			active = true
			break
		}
	}
	return smartdsJobsPartialData{Jobs: jobs, HasActive: active}
}

func (wb *Workbench) handleFeedersPage(w http.ResponseWriter, r *http.Request) {
	feeders := wb.Configs.ListLocalFeeders()
	selectedDSS := r.URL.Query().Get("dss")
	if selectedDSS == "" && len(feeders) > 0 {
		selectedDSS = feeders[0].RelPath
	}

	topoDoc, topoRel, err := wb.Configs.LoadTopology(r.URL.Query().Get("topology"))
	if err != nil {
		wb.renderPage(w, "feeders", feedersPageData{basePageData: wb.newBaseData(r, "feeders", "Topology unavailable", ""), TopologyError: err.Error()})
		return
	}

	savedRuns := wb.Runs.ListRuns()
	selectedRunID := strings.TrimSpace(r.URL.Query().Get("run"))
	var runSummaryPath string
	if selectedRunID != "" {
		if rd, lErr := wb.Runs.LoadRun(selectedRunID); lErr == nil {
			runSummaryPath = rd.SummaryPath
		}
	}

	var graph *FeederGraph
	var graphErr string
	var secCount int
	if selectedDSS != "" {
		g, gErr := wb.Configs.ExtractFeederGraph(r.Context(), selectedDSS, runSummaryPath)
		if gErr != nil {
			graphErr = gErr.Error()
		} else {
			EnrichFeederGraphWithTopology(g, topoDoc)
			graph = g
			for _, b := range g.Buses {
				if b.IsSecondary {
					secCount++
				}
			}
		}
	}

	data := feedersPageData{
		basePageData: wb.newBaseData(
			r,
			"feeders",
			"Network & Feeder Manager",
			"Interactive HTML5 Canvas OpenDSS and OEDI SMART-DS feeder topology viewer and DER placement manager.",
		),
		Feeders:            feeders,
		SelectedDSS:        selectedDSS,
		SavedRuns:          savedRuns,
		SelectedRunID:      selectedRunID,
		TopologyPath:       topoRel,
		TopologyRevision:   topoDoc.revision,
		TopologyDoc:        topoDoc,
		Graph:              graph,
		GraphError:         graphErr,
		SecondaryBusCount:  secCount,
		SuggestedNextDERID: nextDERID(topoDoc),
		JobsData:           wb.buildJobsPartialData(),
	}
	wb.renderPage(w, "feeders", data)
}

func (wb *Workbench) handleFeederGraphAPI(w http.ResponseWriter, r *http.Request) {
	dssPath := r.URL.Query().Get("dss")
	runID := r.URL.Query().Get("run")
	topoPath := r.URL.Query().Get("topology")
	var sumPath string
	if runID != "" {
		if rd, err := wb.Runs.LoadRun(runID); err == nil {
			sumPath = rd.SummaryPath
		}
	}
	graph, err := wb.Configs.ExtractFeederGraph(r.Context(), dssPath, sumPath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if topoDoc, _, tErr := wb.Configs.LoadTopology(topoPath); tErr == nil && topoDoc != nil {
		EnrichFeederGraphWithTopology(graph, topoDoc)
	}
	writeJSON(w, http.StatusOK, graph)
}

// Only return the selected bus and page. Do not expose credential paths
// or unrelated devices in the inspector.
func (wb *Workbench) handleBusInventory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	bus := strings.ToLower(strings.TrimSpace(q.Get("bus")))
	if bus == "" {
		writeJSONError(w, 400, "bus is required")
		return
	}
	doc, _, err := wb.Configs.LoadTopology(q.Get("topology"))
	if err != nil {
		writeJSONError(w, 400, err.Error())
		return
	}
	if rev := q.Get("revision"); rev != "" && rev != doc.revision {
		writeJSONError(w, 409, "Topology changed. Reload the feeder.")
		return
	}
	matches := func(v string) bool {
		base, _, _ := strings.Cut(strings.TrimSpace(v), ".")
		return strings.EqualFold(base, bus)
	}
	var devices, homes []string
	houseSpecs := map[string]HouseSpec{}
	for id, h := range doc.Houses {
		if matches(h.Bus) {
			houseSpecs[id] = h
		}
	}
	for id, d := range doc.DERs {
		if matches(d.Bus) {
			devices = append(devices, id)
			hid := EffectiveDERHouseID(d)
			if _, ok := houseSpecs[hid]; !ok && hid != "" {
				spec := doc.Houses[hid]
				if spec.Bus == "" {
					spec.Bus = d.Bus
				}
				houseSpecs[hid] = spec
			}
		}
	}
	for id := range houseSpecs {
		homes = append(homes, id)
	}
	sort.Strings(devices)
	sort.Strings(homes)
	pg := inventoryPage(r, "page", max(len(devices), len(homes)), 50)
	ders, houses := []any{}, []any{}
	for _, id := range devices[min(len(devices), pg.Start):min(len(devices), pg.End)] {
		d := doc.DERs[id]
		ders = append(ders, map[string]any{"id": id, "spec": map[string]any{"bus": d.Bus, "house_id": d.HouseID, "kv": d.KV, "phases": d.Phases, "conn": d.Conn, "der_type": d.DERType, "rated_kw": d.RatedKW, "rated_kvar": d.RatedKVar, "capacity_kwh": d.CapacityKWh}})
	}
	for _, id := range homes[min(len(homes), pg.Start):min(len(homes), pg.End)] {
		houses = append(houses, map[string]any{"id": id, "spec": houseSpecs[id]})
	}
	writeJSON(w, 200, map[string]any{"ders": ders, "houses": houses, "page": pg.Number, "pages": pg.Pages})
}

type inventoryWindow struct {
	Start, End, Total, Number, Pages int
	Previous, Next                   string
}

func inventoryPage(r *http.Request, key string, total, size int) inventoryWindow {
	q := r.URL.Query()
	n, _ := strconv.Atoi(q.Get(key))
	pages := max(1, (total+size-1)/size)
	n = min(pages, max(1, n))
	pg := inventoryWindow{Start: (n - 1) * size, End: min(total, n*size), Total: total, Number: n, Pages: pages}
	q.Del("house")
	q.Del("msg")
	q.Del("err")
	if n > 1 {
		q.Set(key, strconv.Itoa(n-1))
		pg.Previous = "?" + q.Encode()
	}
	if n < pages {
		q.Set(key, strconv.Itoa(n+1))
		pg.Next = "?" + q.Encode()
	}
	return pg
}

type smartdsBrowsePartialData struct {
	Result *S3BrowseResult
	Error  string
}

func (wb *Workbench) handleSmartDSBrowsePartial(w http.ResponseWriter, r *http.Request) {
	prefix := r.URL.Query().Get("prefix")
	res, err := wb.SmartDS.ListPrefix(r.Context(), prefix)
	if err != nil {
		requestError(w, r, err.Error(), http.StatusBadGateway)
		return
	}
	wb.renderPartial(w, "partial_smartds_browse", smartdsBrowsePartialData{Result: res})
}

func (wb *Workbench) handleSmartDSJobsPartial(w http.ResponseWriter, r *http.Request) {
	wb.renderPartial(w, "partial_smartds_jobs", wb.buildJobsPartialData())
}

type smartdsGuidePartialData struct {
	Content string
	Error   string
}

func (wb *Workbench) handleSmartDSGuidePartial(w http.ResponseWriter, r *http.Request) {
	guide, err := wb.SmartDS.FetchUserGuide(r.Context())
	if err != nil {
		requestError(w, r, err.Error(), http.StatusBadGateway)
		return
	}
	wb.renderPartial(w, "partial_smartds_guide", smartdsGuidePartialData{Content: guide})
}

func (wb *Workbench) handleSmartDSDownload(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		requestError(w, r, "invalid form", http.StatusBadRequest)
		return
	}
	prefix := r.FormValue("prefix")
	if _, err := wb.SmartDS.StartDownload(prefix); err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, ErrDuplicateDownload) {
			code = http.StatusConflict
		}
		if errors.Is(err, ErrDownloadBusy) {
			code = http.StatusTooManyRequests
		}
		requestError(w, r, err.Error(), code)
		return
	}
	wb.renderPartial(w, "partial_smartds_jobs", wb.buildJobsPartialData())
}

// ---------------------------------------------------------------------------
// 2. DER Fleet & Schedules (/ui/ders)
// ---------------------------------------------------------------------------

var commonClimateLocations = []string{
	"Denver Intl AP, CO",
	"Phoenix-Sky Harbor Intl AP, AZ",
	"San Francisco Intl AP, CA",
	"Chicago-OHare Intl AP, IL",
	"Houston-Bush Intercontinental, TX",
	"Miami Intl AP, FL",
	"Atlanta-Hartsfield-Jackson Int, GA",
	"Boston-Logan Intl AP, MA",
	"Minneapolis-St Paul Intl AP, MN",
}

type dersPageData struct {
	TopologyError string
	basePageData
	TopologyFiles          []string
	TopologyRevision       string
	TopologyPath           string
	TopologyDoc            *TopologyDoc
	DERViews               []DERView
	TotalDERCount          int
	DERPage, HousePage     inventoryWindow
	DERSearch, HouseSearch string
	QuickHouseViews        []HouseView
	SelectedHouse          HouseView
	Feeders                []FeederEntry
	SelectedDSS            string
	ClimateLocations       []string
	DistConfig             FleetDistributionConfig
	DistPresets            map[string]FleetDistributionConfig
	FleetSummary           DistributionSummary
	TotalRatedKW           float64
	TotalRatedKVar         float64
	AuthorizedCount        int
	SuggestedCertCount     int
	SuggestedNextDERID     string
}

type housePreviewPartialData struct {
	Preview *HouseProfilePreview
	Error   string
}

func (wb *Workbench) handleDERsPage(w http.ResponseWriter, r *http.Request) {
	files := wb.Configs.ListTopologyFiles()
	topoDoc, topoRel, err := wb.Configs.LoadTopology(r.URL.Query().Get("topology"))
	if err != nil {
		wb.renderPage(w, "ders", dersPageData{basePageData: wb.newBaseData(r, "ders", "Topology unavailable", ""), TopologyError: err.Error()})
		return
	}
	q := r.URL.Query()
	derQuery, houseQuery := strings.TrimSpace(q.Get("der_q")), strings.TrimSpace(q.Get("house_q"))
	derFilter, houseFilter := strings.ToLower(derQuery), strings.ToLower(houseQuery)
	var ids []string
	authCount := 0
	for id, d := range topoDoc.DERs {
		if derFilter == "" || strings.Contains(strings.ToLower(strings.Join([]string{id, d.Bus, d.HouseID, d.DERType, d.LFDI, d.SFDI}, " ")), derFilter) {
			ids = append(ids, id)
		}
		if wb.Configs.reg != nil && d.LFDI != "" && wb.Configs.reg.IsAuthorized(strings.ToUpper(d.LFDI)) {
			authCount++
		}
	}
	sort.Strings(ids)
	derPage := inventoryPage(r, "der_page", len(ids), 50)
	shownViews := wb.Configs.derViews(topoDoc, ids[derPage.Start:derPage.End])
	houseViews := wb.Configs.BuildHouseViews(topoDoc)
	if houseFilter != "" {
		filtered := houseViews[:0]
		for _, h := range houseViews {
			if strings.Contains(strings.ToLower(h.ID+" "+h.Spec.Bus+" "+h.Spec.LoadName), houseFilter) {
				filtered = append(filtered, h)
			}
		}
		houseViews = filtered
	}
	housePage := inventoryPage(r, "house_page", len(houseViews), 20)
	quickHouses := houseViews[housePage.Start:housePage.End]
	fleetSummary := ComputeFleetSummary(topoDoc)

	feeders := wb.Configs.ListLocalFeeders()
	selectedDSS := strings.TrimSpace(r.URL.Query().Get("dss"))
	if selectedDSS == "" && topoDoc.Distribution != nil && strings.TrimSpace(topoDoc.Distribution.FeederDSS) != "" {
		selectedDSS = topoDoc.Distribution.FeederDSS
	}
	if selectedDSS == "" && len(feeders) > 0 {
		selectedDSS = feeders[0].RelPath
	}

	distCfg := DefaultFleetDistributionConfig()
	if topoDoc.Distribution != nil {
		distCfg = *topoDoc.Distribution
	}
	if distCfg.FeederDSS == "" {
		distCfg.FeederDSS = selectedDSS
	}
	presets := map[string]FleetDistributionConfig{
		PresetRECSBaseline: FleetPresetConfig(PresetRECSBaseline),
		PresetMid2030:      FleetPresetConfig(PresetMid2030),
		PresetHigh2040:     FleetPresetConfig(PresetHigh2040),
	}

	reqHouseID := strings.TrimSpace(r.URL.Query().Get("house"))
	var selectedHouse HouseView
	if len(houseViews) > 0 {
		selectedHouse = quickHouses[0]
		for _, hv := range houseViews {
			if hv.ID == reqHouseID {
				selectedHouse = hv
				break
			}
		}
	} else {
		defDHW := DefaultDHWProfileSpec()
		selectedHouse = HouseView{
			Spec:         HouseSpec{DHWProfile: &defDHW},
			EffectiveDHW: defDHW,
		}
	}

	certCount := max(1, fleetSummary.MTLSClients)

	data := dersPageData{
		basePageData: wb.newBaseData(
			r,
			"ders",
			"DER Fleet & Schedules",
			"House-centric statistical DER fleet distributor, interactive residential cutaway studio, Option B NREL DHW schedules, and per-bus debug overrides.",
		),
		TopologyFiles:    files,
		TopologyPath:     topoRel,
		TopologyRevision: topoDoc.revision,
		TopologyDoc:      topoDoc,
		DERViews:         shownViews,
		TotalDERCount:    len(topoDoc.DERs), DERPage: derPage, HousePage: housePage, DERSearch: derQuery, HouseSearch: houseQuery,
		QuickHouseViews:    quickHouses,
		SelectedHouse:      selectedHouse,
		Feeders:            feeders,
		SelectedDSS:        selectedDSS,
		ClimateLocations:   commonClimateLocations,
		DistConfig:         distCfg,
		DistPresets:        presets,
		FleetSummary:       fleetSummary,
		TotalRatedKW:       fleetSummary.TotalRatedKW,
		TotalRatedKVar:     fleetSummary.TotalRatedKVar,
		AuthorizedCount:    authCount,
		SuggestedCertCount: certCount,
		SuggestedNextDERID: nextDERID(topoDoc),
	}
	wb.renderPage(w, "ders", data)
}

type distributeRequestPayload struct {
	Revision        string                            `json:"topology_revision"`
	Topology        string                            `json:"topology,omitempty"`
	FeederDSS       string                            `json:"feeder_dss,omitempty"`
	Preset          string                            `json:"preset,omitempty"`
	SpatialMode     string                            `json:"spatial_mode,omitempty"`
	PeerAlpha       *float64                          `json:"peer_alpha,omitempty"`
	PairBESSWithPV  *bool                             `json:"pair_bess_with_pv,omitempty"`
	EnforceAllDHW   *bool                             `json:"enforce_all_dhw,omitempty"`
	MTLSMode        string                            `json:"mtls_mode,omitempty"`
	Seed            *int64                            `json:"seed,omitempty"`
	ClimateLocation string                            `json:"climate_location,omitempty"`
	StartDay        *int                              `json:"start_day,omitempty"`
	Devices         map[string]DeviceDistributionSpec `json:"devices,omitempty"`
}

type distributeResponsePayload struct {
	TopologyPath string                  `json:"topology_path"`
	Summary      DistributionSummary     `json:"summary"`
	Distribution FleetDistributionConfig `json:"distribution"`
}

func (wb *Workbench) handleDERDistribute(w http.ResponseWriter, r *http.Request) {
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	wantsJSON := strings.Contains(ct, "application/json") || strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/json")

	var topoRel string
	var redir string
	cfg := DefaultFleetDistributionConfig()

	if strings.Contains(ct, "application/json") {
		var payload distributeRequestPayload
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			requestError(w, r, fmt.Sprintf("invalid JSON body: %v", err), http.StatusBadRequest)
			return
		}
		topoRel = payload.Topology
		if !wb.checkRevision(w, r, topoRel, payload.Revision) {
			return
		}
		if payload.Preset != "" {
			cfg = FleetPresetConfig(payload.Preset)
		}
		if payload.FeederDSS != "" {
			cfg.FeederDSS = payload.FeederDSS
		}
		if payload.SpatialMode != "" {
			cfg.SpatialMode = payload.SpatialMode
		}
		if payload.PeerAlpha != nil {
			cfg.PeerAlpha = *payload.PeerAlpha
		}
		if payload.PairBESSWithPV != nil {
			cfg.PairBESSWithPV = *payload.PairBESSWithPV
		}
		if payload.EnforceAllDHW != nil {
			cfg.EnforceAllDHW = *payload.EnforceAllDHW
		}
		if payload.MTLSMode != "" {
			cfg.MTLSMode = payload.MTLSMode
		}
		if payload.Seed != nil {
			cfg.Seed = *payload.Seed
		}
		if payload.ClimateLocation != "" {
			cfg.ClimateLocation = payload.ClimateLocation
		}
		if payload.StartDay != nil {
			cfg.StartDay = *payload.StartDay
		}
		if len(payload.Devices) > 0 {
			for k, v := range payload.Devices {
				cfg.Devices[strings.ToLower(strings.TrimSpace(k))] = v
			}
		}
	} else {
		if err := r.ParseForm(); err != nil {
			requestError(w, r, "invalid form", http.StatusBadRequest)
			return
		}
		topoRel = r.FormValue("topology")
		redir = r.FormValue("redirect")
		if rawJSON := strings.TrimSpace(r.PostForm.Get("distribution_json")); rawJSON != "" {
			var parsed FleetDistributionConfig
			if err := json.Unmarshal([]byte(rawJSON), &parsed); err != nil {
				redirectWithFlash(w, r, "/ui/ders?topology="+url.QueryEscape(topoRel), "err", fmt.Sprintf("Invalid distribution config: %v", err))
				return
			}
			if err := validateInspector([]byte(rawJSON), parsed); err != nil {
				redirectWithFlash(w, r, "/ui/ders?topology="+url.QueryEscape(topoRel), "err", err.Error())
				return
			}
			cfg = parsed
		} else {
			requestError(w, r, "missing fleet inspector data", 400)
			return
		}
		if dss := strings.TrimSpace(r.FormValue("feeder_dss")); dss != "" {
			cfg.FeederDSS = dss
		}
		if preset := strings.TrimSpace(r.FormValue("preset")); preset != "" {
			cfg.Preset = preset
		}
		if sm := strings.TrimSpace(r.FormValue("spatial_mode")); sm != "" {
			cfg.SpatialMode = sm
		}
		if rawAlpha := strings.TrimSpace(r.FormValue("peer_alpha")); rawAlpha != "" {
			a, err := strconv.ParseFloat(rawAlpha, 64)
			if err != nil {
				requestError(w, r, "invalid peer alpha", 400)
				return
			}
			cfg.PeerAlpha = a
		}
		if r.FormValue("pair_bess_with_pv_present") != "" {
			v := r.FormValue("pair_bess_with_pv")
			cfg.PairBESSWithPV = v == "on" || v == "true" || v == "1"
		}
		if mode := strings.TrimSpace(r.FormValue("mtls_mode")); mode != "" {
			cfg.MTLSMode = mode
		}
		if r.PostForm.Has("seed") {
			seed, err := strconv.ParseInt(r.PostForm.Get("seed"), 10, 64)
			if err != nil {
				requestError(w, r, "invalid seed", 400)
				return
			}
			cfg.Seed = seed
		}
	}

	savedRel, doc, summary, err := wb.Configs.DistributeFleet(r.Context(), topoRel, cfg)
	if err != nil {
		if wantsJSON {
			requestError(w, r, err.Error(), http.StatusBadRequest)
			return
		}
		target := "/ui/ders?topology=" + url.QueryEscape(topoRel)
		redirectWithFlash(w, r, target, "err", err.Error())
		return
	}

	if wantsJSON {
		writeJSON(w, http.StatusOK, distributeResponsePayload{
			TopologyPath: savedRel,
			Summary:      summary,
			Distribution: *doc.Distribution,
		})
		return
	}

	if redir == "" {
		redir = fmt.Sprintf("/ui/ders?topology=%s&dss=%s", url.QueryEscape(savedRel), url.QueryEscape(doc.Distribution.FeederDSS))
	}
	msg := fmt.Sprintf(
		"Distributed %d DERs across %d residential homes (%s, α=%.2f, %d/%d BESS paired w/ PV, %d mTLS clients) into %s",
		summary.DistributedDERs,
		summary.FeederHomes,
		summary.SpatialMode,
		summary.PeerAlpha,
		summary.BESSPairedPV,
		summary.BESSCount,
		summary.MTLSClients,
		savedRel,
	)
	redirectWithFlash(w, r, redir, "msg", msg)
}

func validateInspector(raw []byte, cfg FleetDistributionConfig) error {
	// JSON null and missing numbers both decode as zero in value fields.
	// Penetration and seed are the two inspector numbers where zero is valid.
	var input struct {
		Seed    *int64 `json:"seed"`
		Devices map[string]struct {
			Pct *float64 `json:"penetration_pct"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		return err
	}
	if input.Seed == nil || strings.TrimSpace(cfg.ClimateLocation) == "" {
		return fmt.Errorf("seed and climate are required")
	}
	for _, k := range OrderedDistributorDeviceKeys {
		if d, ok := cfg.Devices[k]; !ok || input.Devices[k].Pct == nil || d.RatingMode == "" {
			return fmt.Errorf("missing inspector category %s", k)
		}
	}
	return NormalizeAndValidateFleetDistributionConfig(&cfg)
}

func nextDERID(doc *TopologyDoc) string {
	for i := 1; ; i++ {
		id := fmt.Sprintf("der_%04d", i)
		if _, ok := doc.DERs[id]; !ok {
			return id
		}
	}
}

// A missing field is unchanged. Empty optional text/JSON explicitly clears it.
func applyDERForm(f url.Values, d *DERSpec) error {
	for k, dst := range map[string]*string{"bus": &d.Bus, "house_id": &d.HouseID, "der_type": &d.DERType, "appliance_role": &d.ApplianceRole, "cert": &d.Cert, "conn": &d.Conn} {
		if f.Has(k) {
			*dst = strings.TrimSpace(f.Get(k))
		}
	}
	for k, dst := range map[string]*float64{"kv": &d.KV, "rated_kw": &d.RatedKW, "rated_kvar": &d.RatedKVar, "capacity_kwh": &d.CapacityKWh} {
		if !f.Has(k) {
			continue
		}
		v, err := strconv.ParseFloat(f.Get(k), 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("invalid %s", k)
		}
		*dst = v
	}
	if f.Has("phases") {
		n, err := strconv.Atoi(f.Get("phases"))
		if err != nil || n < 1 || n > 3 {
			return fmt.Errorf("invalid phases")
		}
		d.Phases = n
	}
	for k, dst := range map[string]any{"volt_var_json": &d.VoltVarCurve, "schedule_json": &d.Schedule} {
		if !f.Has(k) {
			continue
		}
		raw := strings.TrimSpace(f.Get(k))
		if raw == "" {
			raw = "null"
		}
		if err := json.Unmarshal([]byte(raw), dst); err != nil {
			return fmt.Errorf("invalid %s: %w", k, err)
		}
	}
	return nil
}

func (wb *Workbench) handleDERUpsert(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		requestError(w, r, "invalid form", http.StatusBadRequest)
		return
	}
	redir := r.FormValue("redirect")
	if redir == "" {
		redir = "/ui/ders"
	}

	topoRel := r.FormValue("topology")
	derID := r.FormValue("der_id")
	var savedRel string
	var err error
	switch r.PostForm.Get("operation") {
	case "create":
		var d DERSpec
		if err = applyDERForm(r.PostForm, &d); err == nil {
			savedRel, err = wb.Configs.CreateDER(topoRel, derID, d)
		}
	case "update":
		savedRel, err = wb.Configs.UpdateDER(topoRel, derID, func(d *DERSpec) error { return applyDERForm(r.PostForm, d) })
	default:
		requestError(w, r, "expected create or update operation", 400)
		return
	}
	if err != nil {
		redirectWithFlash(w, r, redir, "err", err.Error())
		return
	}
	if strings.HasPrefix(redir, "/ui/ders") {
		redir = "/ui/ders?topology=" + url.QueryEscape(savedRel)
	}
	redirectWithFlash(w, r, redir, "msg", fmt.Sprintf("Saved %s in %s", derID, savedRel))
}

func (wb *Workbench) handleDERDelete(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		requestError(w, r, "invalid form", http.StatusBadRequest)
		return
	}
	topoRel := r.FormValue("topology")
	derID := r.FormValue("der_id")
	redir := strings.TrimSpace(r.FormValue("redirect"))
	savedRel, err := wb.Configs.DeleteDER(topoRel, derID)
	if err != nil {
		if redir == "" {
			redir = "/ui/ders"
		}
		redirectWithFlash(w, r, redir, "err", err.Error())
		return
	}
	if redir == "" {
		redir = "/ui/ders?topology=" + url.QueryEscape(savedRel)
	}
	redirectWithFlash(w, r, redir, "msg", fmt.Sprintf("Removed %s from %s", derID, savedRel))
}

func (wb *Workbench) handleDERRegenCerts(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		requestError(w, r, "invalid form", http.StatusBadRequest)
		return
	}
	topoRel := r.FormValue("topology")
	count, err := strconv.Atoi(r.FormValue("count"))
	if err != nil || count <= 0 {
		requestError(w, r, "invalid certificate count", 400)
		return
	}
	savedRel, err := wb.Configs.RegenerateCertsAndSync(r.Context(), topoRel, count)
	if err != nil {
		redirectWithFlash(w, r, "/ui/ders?topology="+url.QueryEscape(topoRel), "err", err.Error())
		return
	}
	redirectWithFlash(w, r, "/ui/ders?topology="+url.QueryEscape(savedRel), "msg", fmt.Sprintf("Minted client certs, updated SQLite registry, and synced LFDI/SFDI in %s", savedRel))
}

func parseHouseSpecFromForm(r *http.Request) (HouseSpec, error) {
	dhw := DefaultDHWProfileSpec()
	for key, dst := range map[string]*int{"bedrooms": &dhw.Bedrooms, "start_day": &dhw.StartDay, "num_days": &dhw.NumDays, "seed": &dhw.Seed} {
		if !r.Form.Has(key) {
			continue
		}
		v, err := strconv.Atoi(strings.TrimSpace(r.Form.Get(key)))
		if err != nil || key != "seed" && v <= 0 {
			return HouseSpec{}, fmt.Errorf("invalid %s", key)
		}
		*dst = v
	}
	for key, dst := range map[string]*float64{"tank_temp_f": &dhw.TankTempF, "mixed_temp_f": &dhw.MixedTempF, "dryer_delay_min": &dhw.DryerDelayMin, "dryer_duration_min": &dhw.DryerDurationMin} {
		if !r.Form.Has(key) {
			continue
		}
		v, err := strconv.ParseFloat(r.Form.Get(key), 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return HouseSpec{}, fmt.Errorf("invalid %s", key)
		}
		*dst = v
	}

	enabled := r.FormValue("dhw_enabled") == "on" || r.FormValue("dhw_enabled") == "true" || r.FormValue("dhw_enabled") == "1"
	if r.FormValue("dhw_enabled_present") == "" && r.FormValue("dhw_enabled") == "" {
		enabled = true
	}
	incDryer := r.FormValue("include_dryer") == "on" || r.FormValue("include_dryer") == "true" || r.FormValue("include_dryer") == "1"
	if r.FormValue("include_dryer_present") == "" && r.FormValue("include_dryer") == "" {
		incDryer = true
	}

	dhw.Enabled, dhw.IncludeDryer = enabled, incDryer
	dhw.ClimateLocation = strings.TrimSpace(r.FormValue("climate_location"))
	bus := strings.TrimSpace(r.FormValue("bus"))
	loadName := strings.TrimSpace(r.FormValue("load_name"))
	if bus == "" {
		bus = loadName
	}

	return HouseSpec{
		Bus:        bus,
		LoadName:   loadName,
		DHWProfile: &dhw,
	}, nil
}

func (wb *Workbench) handleHouseUpsert(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		requestError(w, r, "invalid form", http.StatusBadRequest)
		return
	}
	topoRel := r.FormValue("topology")
	houseID := strings.TrimSpace(r.FormValue("house_id"))
	redir := "/ui/ders?topology=" + url.QueryEscape(topoRel)

	spec, err := parseHouseSpecFromForm(r)
	if err != nil {
		requestError(w, r, err.Error(), 400)
		return
	}
	if spec.DHWProfile.Enabled {
		g, err := wb.Configs.ExtractFeederGraph(r.Context(), r.FormValue("dss"), "")
		if err == nil {
			err = g.confirmLoad(spec.Bus, spec.LoadName)
		}
		if err != nil {
			redirectWithFlash(w, r, redir, "err", err.Error())
			return
		}
	}
	savedRel, err := wb.Configs.UpsertHouse(topoRel, houseID, spec)
	if err != nil {
		redirectWithFlash(w, r, redir, "err", err.Error())
		return
	}
	target := fmt.Sprintf("/ui/ders?topology=%s&house=%s", url.QueryEscape(savedRel), url.QueryEscape(houseID))
	if dss := strings.TrimSpace(r.FormValue("dss")); dss != "" {
		target += "&dss=" + url.QueryEscape(dss)
	}
	redirectWithFlash(w, r, target, "msg", fmt.Sprintf("Saved house %s (Load.%s, seed=%d) in %s", houseID, spec.LoadName, spec.DHWProfile.Seed, savedRel))
}

func (wb *Workbench) handleHouseDelete(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		requestError(w, r, "invalid form", http.StatusBadRequest)
		return
	}
	topoRel := r.FormValue("topology")
	houseID := strings.TrimSpace(r.FormValue("house_id"))
	savedRel, err := wb.Configs.DeleteHouse(topoRel, houseID)
	if err != nil {
		redirectWithFlash(w, r, "/ui/ders?topology="+url.QueryEscape(topoRel), "err", err.Error())
		return
	}
	redirectWithFlash(w, r, "/ui/ders?topology="+url.QueryEscape(savedRel), "msg", fmt.Sprintf("Removed explicit house config %s from %s", houseID, savedRel))
}

type housePreviewPayload struct {
	FormRevision string     `json:"form_revision"`
	DSS          string     `json:"dss"`
	Topology     string     `json:"topology"`
	HouseID      string     `json:"house_id"`
	StepSeconds  int        `json:"step_seconds"`
	Steps        int        `json:"steps"`
	RegenSeed    bool       `json:"regen_seed"`
	HouseSpec    *HouseSpec `json:"house_spec,omitempty"`
}

func nextPreviewSeed(prev int) int {
	next := int((time.Now().UnixNano()/1000)%900000) + 100000
	if next == prev {
		next++
	}
	return next
}

func (wb *Workbench) runHousePreviewFromRequest(r *http.Request) (*HouseProfilePreview, error) {
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	var dssPath, topoRel, houseID, revision string
	stepSeconds := 300
	steps := 288
	var override *HouseSpec
	regenSeed := false

	if strings.Contains(ct, "application/json") {
		var body housePreviewPayload
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return nil, fmt.Errorf("invalid JSON body: %w", err)
		}
		dssPath = body.DSS
		topoRel = body.Topology
		houseID = body.HouseID
		revision = body.FormRevision
		if body.StepSeconds < 0 || body.Steps < 0 {
			return nil, errors.New("invalid preview horizon")
		}
		if body.StepSeconds > 0 {
			stepSeconds = body.StepSeconds
		}
		if body.Steps > 0 {
			steps = body.Steps
		}
		regenSeed = body.RegenSeed
		override = body.HouseSpec
	} else {
		if err := r.ParseForm(); err != nil {
			return nil, err
		}
		dssPath, topoRel, houseID, revision = r.FormValue("dss"), r.FormValue("topology"), r.FormValue("house_id"), r.FormValue("form_revision")
		for key, dst := range map[string]*int{"step_seconds": &stepSeconds, "steps": &steps} {
			if !r.Form.Has(key) {
				continue
			}
			n, err := strconv.Atoi(r.Form.Get(key))
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("invalid %s", key)
			}
			*dst = n
		}
		regenSeed = r.FormValue("regen_seed") == "true" || r.FormValue("regen_seed") == "1" || r.URL.Query().Get("regen_seed") == "1"
		if r.Method == http.MethodPost && (r.FormValue("bedrooms") != "" || r.FormValue("climate_location") != "" || r.FormValue("seed") != "" || regenSeed) {
			sp, err := parseHouseSpecFromForm(r)
			if err != nil {
				return nil, err
			}
			if sp.Bus == "" {
				sp.Bus = houseID
			}

			override = &sp
		}
	}

	if regenSeed {
		if override == nil {
			def := DefaultDHWProfileSpec()
			override = &HouseSpec{
				Bus: houseID,

				DHWProfile: &def,
			}
		} else if override.DHWProfile == nil {
			def := DefaultDHWProfileSpec()
			override.DHWProfile = &def
		}
		override.DHWProfile.Seed = nextPreviewSeed(override.DHWProfile.Seed)
	}

	if steps > 2000 || stepSeconds > 64800 {
		return nil, errors.New("preview horizon too large")
	}
	preview, err := wb.Configs.PreviewHouseProfile(r.Context(), dssPath, topoRel, houseID, stepSeconds, steps, override)
	if err != nil {
		return nil, err
	}
	if preview == nil || preview.HouseID != strings.TrimSpace(houseID) {
		return nil, errors.New("unexpected house in preview response")
	}
	result := *preview
	result.FormRevision = revision
	return &result, nil
}

func (wb *Workbench) handleHouseProfilePreviewAPI(w http.ResponseWriter, r *http.Request) {
	preview, err := wb.runHousePreviewFromRequest(r)
	if r.Header.Get("HX-Request") == "true" || r.URL.Query().Get("format") == "html" {
		if err != nil {
			requestError(w, r, err.Error(), 400)
			return
		}
		wb.renderPartial(w, "partial_house_profile_preview", housePreviewPartialData{Preview: preview})
		return
	}
	if err != nil {
		requestError(w, r, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

func (wb *Workbench) handleHouseProfilePreviewPartial(w http.ResponseWriter, r *http.Request) {
	preview, err := wb.runHousePreviewFromRequest(r)
	if err != nil {
		requestError(w, r, err.Error(), 400)
		return
	}
	wb.renderPartial(w, "partial_house_profile_preview", housePreviewPartialData{Preview: preview})
}

// ---------------------------------------------------------------------------
// 3. Scenario Builder & Run Controls (/ui/scenarios)
// ---------------------------------------------------------------------------

type scenariosPageData struct {
	basePageData
	Presets         []ScenarioPreset
	Feeders         []FeederEntry
	TopologyFiles   []string
	DefaultTopology string
	DefaultMockDSS  bool
	ActiveRun       *RunMeta
	ActiveLogs      []string
	ProgressPct     int
}

func (wb *Workbench) handleScenariosPage(w http.ResponseWriter, r *http.Request) {
	active, logs := wb.Runs.ActiveRun()
	pct := 0
	if active != nil && active.Steps > 0 {
		pct = (active.CurrentStep * 100) / active.Steps
		if pct > 100 {
			pct = 100
		}
	}

	data := scenariosPageData{
		basePageData: wb.newBaseData(
			r,
			"scenarios",
			"Scenario Builder & Run Controls",
			"Configure and execute live IEEE 2030.5 mTLS + OpenDSS co-simulation scenarios with simulated clock control.",
		),
		Presets:         wb.Configs.ListScenarioPresets(),
		Feeders:         wb.Configs.ListLocalFeeders(),
		TopologyFiles:   wb.Configs.ListTopologyFiles(),
		DefaultTopology: wb.Configs.DefaultActiveTopologyRel(),
		DefaultMockDSS:  true,
		ActiveRun:       active,
		ActiveLogs:      logs,
		ProgressPct:     pct,
	}
	wb.renderPage(w, "scenarios", data)
}

// Preset saves and launches must interpret the same form identically.
func runForm(r *http.Request) (RunRequest, error) {
	var req RunRequest
	if err := r.ParseForm(); err != nil {
		return req, err
	}
	f := r.PostForm
	req.Label, req.Scenario = f.Get("label"), f.Get("scenario")
	req.FeederDSS, req.TopologyPath = f.Get("feeder_dss"), f.Get("topology_path")
	for _, key := range []string{"feeder_dss", "topology_path", "scenario"} {
		if f.Has(key) && strings.TrimSpace(f.Get(key)) == "" {
			return req, fmt.Errorf("missing %s", key)
		}
	}
	req.defaults()
	for key, dst := range map[string]*int{"step_seconds": &req.StepSeconds, "mup_post_rate": &req.MUPPostRate, "steps": &req.Steps, "workers": &req.Workers} {
		if !f.Has(key) {
			continue
		}
		n, err := strconv.Atoi(f.Get(key))
		if err != nil || n <= 0 {
			return req, fmt.Errorf("invalid %s", key)
		}
		*dst = n
	}
	for key, dst := range map[string]*bool{"mock_dss": &req.MockDSS, "reset_db": &req.ResetDB} {
		if f.Get(key) == "" {
			continue
		}
		v, err := strconv.ParseBool(f.Get(key))
		if err != nil {
			return req, fmt.Errorf("invalid %s", key)
		}
		*dst = v
	}
	if raw := strings.TrimSpace(f.Get("power_kw")); raw != "" {
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return req, errors.New("invalid power_kw")
		}
		req.PowerKW = &v
	}
	return req, req.validate()
}

func (wb *Workbench) handleScenarioSave(w http.ResponseWriter, r *http.Request) {
	req, err := runForm(r)
	if err != nil {
		requestError(w, r, err.Error(), 400)
		return
	}
	preset := ScenarioPreset{ID: r.PostForm.Get("id"), Label: req.Label, Scenario: req.Scenario,
		FeederDSS: req.FeederDSS, TopologyPath: req.TopologyPath, StepSeconds: req.StepSeconds,
		MUPPostRate: req.MUPPostRate, Steps: req.Steps, Workers: req.Workers, MockDSS: req.MockDSS, ResetDB: req.ResetDB, PowerKW: req.PowerKW}
	if err := wb.Configs.SaveScenarioPreset(preset); err != nil {
		requestError(w, r, err.Error(), 400)
		return
	}
	redirectWithFlash(w, r, "/ui/scenarios", "msg", fmt.Sprintf("Saved scenario preset %q", preset.ID))
}

func (wb *Workbench) handleSystemReset(w http.ResponseWriter, r *http.Request) {
	cs := wb.Configs
	cs.operations.Lock()
	defer cs.operations.Unlock()
	cs.edits.Lock()
	defer cs.edits.Unlock()
	if cs.runReserved() {
		requestError(w, r, "Cannot reset during a simulation.", http.StatusConflict)
		return
	}
	if err := wb.Runs.resetFn(); err != nil {
		redirectWithFlash(w, r, "/ui/scenarios", "err", err.Error())
		return
	}
	redirectWithFlash(w, r, "/ui/scenarios", "msg", "Clean-slate reset complete: operational kv cleared, SimClock reset, authorized_devices preserved, TariffProfile re-seeded.")
}

func (wb *Workbench) handleRunStart(w http.ResponseWriter, r *http.Request) {
	req, err := runForm(r)
	if err != nil {
		requestError(w, r, err.Error(), 400)
		return
	}
	meta, err := wb.Runs.StartRun(req)
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		if err != nil {
			code := http.StatusBadRequest
			if errors.Is(err, ErrRunAlreadyActive) {
				code = http.StatusConflict
			}
			requestError(w, r, err.Error(), code)
			return
		}
		writeJSON(w, http.StatusAccepted, meta)
		return
	}
	if err != nil {
		redirectWithFlash(w, r, "/ui/scenarios", "err", err.Error())
		return
	}
	redirectWithFlash(w, r, "/ui/scenarios", "msg", fmt.Sprintf("Started run %s (%s)", meta.RunID, meta.Scenario))
}

func (wb *Workbench) handleRunStop(w http.ResponseWriter, r *http.Request) {
	result := wb.Runs.stopRun(r.PostFormValue("run_id"))
	if result == "stale" {
		requestError(w, r, "The active run changed. Refresh the run status before stopping.", http.StatusConflict)
		return
	}
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		writeJSON(w, http.StatusOK, map[string]string{"status": result})
		return
	}
	switch result {
	case "terminated":
		redirectWithFlash(w, r, "/ui/scenarios", "msg", "Simulation terminated.")
	case "cancellation_requested":
		redirectWithFlash(w, r, "/ui/scenarios", "msg", "Cancellation requested. Waiting for process cleanup.")
	default:
		redirectWithFlash(w, r, "/ui/scenarios", "err", "No active run to stop.")
	}
}

func (wb *Workbench) handleRunState(w http.ResponseWriter, r *http.Request) {
	state := wb.Runs.state(r.URL.Query().Get("logs") != "0")
	base := wb.newBaseData(r, "", "", "")
	state.ClockISO, state.Simulated = base.ClockISO, base.ClockSimulated
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, state)
}

func startSSE(w http.ResponseWriter) bool {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	return writeSSE(w, ": connected\n\n")
}

func writeSSE(w http.ResponseWriter, format string, args ...any) bool {
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return false
	}
	defer rc.SetWriteDeadline(time.Time{})
	if _, err := fmt.Fprintf(w, format, args...); err != nil {
		return false
	}
	return rc.Flush() == nil
}

func (wb *Workbench) handleRunStreamSSE(w http.ResponseWriter, r *http.Request) {
	stream, cancel := wb.Runs.subscribe()
	defer cancel()
	if !startSSE(w) {
		return
	}
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			if !writeSSE(w, ": ping\n\n") {
				return
			}
		case <-stream.wake:
			for _, ev := range wb.Runs.drain(stream) {
				b, err := json.Marshal(ev)
				if err != nil || !writeSSE(w, "id: %d\ndata: %s\n\n", ev.ID, b) {
					return
				}
			}
		}
	}
}

// ---------------------------------------------------------------------------
// 4. Protocol Traffic & Latency Inspector (/ui/traffic)
// ---------------------------------------------------------------------------

type trafficPartialData struct {
	Entries  []TrafficEntry
	Summary  TrafficSummary
	Capacity int
}

type trafficPageData struct {
	basePageData
	Phases      []string
	Filter      TrafficFilter
	TrafficData trafficPartialData
}

func parseTrafficFilter(r *http.Request) TrafficFilter {
	q := r.URL.Query()
	return TrafficFilter{
		Phase:       q.Get("phase"),
		Method:      q.Get("method"),
		StatusClass: q.Get("status"),
		Path:        q.Get("path"),
		LFDI:        q.Get("lfdi"),
		Limit:       250,
	}
}

func (wb *Workbench) handleTrafficPage(w http.ResponseWriter, r *http.Request) {
	filter := parseTrafficFilter(r)
	entries, summary := wb.Traffic.Query(filter)

	data := trafficPageData{
		basePageData: wb.newBaseData(
			r,
			"traffic",
			"Protocol Traffic & Latency Inspector",
			"Metadata-only IEEE 2030.5 mTLS protocol traffic ring buffer, ESI lifecycle phase classifier, and latency percentiles.",
		),
		Phases: AllESIPhases,
		Filter: filter,
		TrafficData: trafficPartialData{
			Entries:  entries,
			Summary:  summary,
			Capacity: wb.Traffic.Capacity(),
		},
	}
	wb.renderPage(w, "traffic", data)
}

func (wb *Workbench) handleTrafficPartial(w http.ResponseWriter, r *http.Request) {
	filter := parseTrafficFilter(r)
	entries, summary := wb.Traffic.Query(filter)
	wb.renderPartial(w, "partial_traffic", trafficPartialData{
		Entries:  entries,
		Summary:  summary,
		Capacity: wb.Traffic.Capacity(),
	})
}

func (wb *Workbench) handleTrafficClear(w http.ResponseWriter, r *http.Request) {
	wb.Traffic.Clear()
	redirectWithFlash(w, r, "/ui/traffic", "msg", "Cleared in-memory protocol metadata ring buffer.")
}

func (wb *Workbench) handleTrafficStreamSSE(w http.ResponseWriter, r *http.Request) {
	ch, cancel := wb.Traffic.Subscribe()
	defer cancel()
	if !startSSE(w) {
		return
	}
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			if !writeSSE(w, ": ping\n\n") {
				return
			}
		case entry, open := <-ch:
			if !open {
				return
			}
			b, err := json.Marshal(entry)
			if err != nil || !writeSSE(w, "data: %s\n\n", b) {
				return
			}
		}
	}
}

// ---------------------------------------------------------------------------
// 5. Measurements, Verification & Settlement (/ui/runs & /ui/runs/{runID})
// ---------------------------------------------------------------------------

// StepRecord's numeric fields cannot distinguish null from zero. Project
// only the plotted fields from the source, retaining every time slot.
type chartStep struct {
	Step      int      `json:"step"`
	Epoch     int64    `json:"epoch"`
	ISOTime   string   `json:"iso_time"`
	Min       *float64 `json:"bus_min_pu"`
	Max       *float64 `json:"bus_max_pu"`
	Avg       *float64 `json:"bus_avg_pu"`
	Losses    *float64 `json:"losses_kw"`
	Scheduled *float64 `json:"scheduled_kwh"`
	Verified  *float64 `json:"verified_kwh"`
	Reactive  *float64 `json:"verified_kvarh"`
}

func chartSteps(path string) ([]chartStep, error) {
	var doc struct {
		Steps []chartStep `json:"step_records"`
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	return doc.Steps, nil
}

type chartPair struct {
	AlignedStepRow
	LossA *float64 `json:"losses_kw_a"`
	LossB *float64 `json:"losses_kw_b"`
}

func alignedCharts(rep *ComparisonReport, a, b *RunDetail) ([]chartPair, error) {
	var losses [2]map[string]*float64
	for i, d := range []*RunDetail{a, b} {
		steps, err := chartSteps(d.SummaryPath)
		if err != nil {
			return nil, err
		}
		losses[i] = map[string]*float64{}
		for _, s := range steps {
			t := time.Unix(s.Epoch, 0)
			if s.ISOTime != "" {
				t, err = time.Parse(time.RFC3339, s.ISOTime)
				if err != nil {
					return nil, err
				}
			}
			losses[i][t.UTC().Format(time.RFC3339)] = s.Losses
		}
	}
	rows := make([]chartPair, 0, len(rep.AlignedSteps))
	for _, r := range rep.AlignedSteps {
		rows = append(rows, chartPair{r, losses[0][r.ISOTimeA], losses[1][r.ISOTimeB]})
	}
	return rows, nil
}

type runsPageData struct {
	ChartSteps []chartStep
	basePageData
	Runs                []RunMeta
	SelectedRun         *RunDetail
	MinPU               *float64
	VoltageObservations int
	MaxPU               *float64
	MeanLossKW          float64
	TotalVerifiedKWh    float64
	FinalBillUSD        float64
	FinalPPYUSD         float64
}

func (wb *Workbench) handleRunsPage(w http.ResponseWriter, r *http.Request) {
	runs := wb.Runs.ListRuns()
	runID := strings.TrimSpace(r.PathValue("runID"))
	if (runID == "" || runID == "latest") && len(runs) > 0 {
		runID = runs[0].RunID
	}

	var steps []chartStep
	var detail *RunDetail
	var minPU, maxPU *float64
	var observations int
	var meanLoss, verKWh, billUSD, ppyUSD float64
	if runID != "" && runID != "latest" {
		if rd, err := wb.Runs.LoadRun(runID); err == nil {
			detail = rd
			if rd.Summary != nil && len(rd.Summary.StepRecords) > 0 {
				steps, err = chartSteps(rd.SummaryPath)
				if err != nil {
					http.Error(w, "Unable to read chart series", 500)
					return
				}
				sr := rd.Summary.StepRecords
				var sumLoss float64
				for _, s := range sr {
					if validVoltage(s) {
						observations++
						if minPU == nil || s.BusMinPU < *minPU {
							minPU = &s.BusMinPU
						}
						if maxPU == nil || s.BusMaxPU > *maxPU {
							maxPU = &s.BusMaxPU
						}
					}
					sumLoss += s.LossesKW
					verKWh += s.VerifiedKWh
				}
				meanLoss = sumLoss / float64(len(sr))
				last := sr[len(sr)-1]
				billUSD = last.CumulativeBillCreditUSD
				ppyUSD = last.CumulativePPYCreditUSD
			}
		}
	}

	data := runsPageData{
		basePageData: wb.newBaseData(
			r,
			"runs",
			"Measurements, Verification & Settlement",
			"Saved OpenDSS co-simulation run charts, MUP telemetry compliance, and settled IEEE 2030.5 Bill/PPY credit ledger.",
		),
		Runs:        runs,
		SelectedRun: detail, ChartSteps: steps,
		MinPU: minPU, VoltageObservations: observations,
		MaxPU:            maxPU,
		MeanLossKW:       meanLoss,
		TotalVerifiedKWh: verKWh,
		FinalBillUSD:     billUSD,
		FinalPPYUSD:      ppyUSD,
	}
	wb.renderPage(w, "runs", data)
}

func (wb *Workbench) handleRunExportCSV(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("runID")
	rd, err := wb.Runs.LoadRun(runID)
	if err != nil || rd.CSVPath == "" {
		http.Error(w, "run CSV not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", runID+"_steps.csv"))
	http.ServeFile(w, r, rd.CSVPath)
}

func (wb *Workbench) handleRunExportJSON(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("runID")
	rd, err := wb.Runs.LoadRun(runID)
	if err != nil || rd.SummaryPath == "" {
		http.Error(w, "run summary JSON not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", runID+"_summary.json"))
	http.ServeFile(w, r, rd.SummaryPath)
}

func (wb *Workbench) handleRunExportTrafficJSON(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("runID")
	rd, err := wb.Runs.LoadRun(runID)
	if err != nil || rd.TrafficStatsPath == "" {
		http.Error(w, "run traffic_stats.json not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", runID+"_traffic_stats.json"))
	http.ServeFile(w, r, rd.TrafficStatsPath)
}

func (wb *Workbench) handlePrivacyRetry(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("runID")
	detail, err := wb.Runs.LoadRun(id)
	if err != nil {
		http.Error(w, err.Error(), 404)
		return
	}
	if detail.Meta.Status != "completed" || detail.Summary == nil {
		http.Error(w, "Privacy analysis requires a completed run with a summary.", 409)
		return
	}
	if err := wb.Runs.queuePrivacy(filepath.Dir(detail.SummaryPath), true); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	http.Redirect(w, r, "/ui/runs/"+id, http.StatusSeeOther)
}

func (wb *Workbench) handleInspectorExport(w http.ResponseWriter, r *http.Request) {
	d, err := wb.Runs.LoadRun(r.PathValue("runID"))
	if err != nil || d.InspectorSnapshotPath == "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Disposition", `attachment; filename="inspector_snapshot.json"`)
	http.ServeFile(w, r, d.InspectorSnapshotPath)
}

func (wb *Workbench) handleRunExportPrivacyJSON(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("runID")
	rd, err := wb.Runs.LoadRun(runID)
	if err != nil || rd.PrivacyReportPath == "" {
		http.Error(w, "run privacy_report.json not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", "privacy_report.json"))
	http.ServeFile(w, r, rd.PrivacyReportPath)
}

func (wb *Workbench) handleRunExportPrivacyTex(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("runID")
	rd, err := wb.Runs.LoadRun(runID)
	if err != nil || rd.PrivacyTableTexPath == "" {
		http.Error(w, "run privacy_table.tex not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/x-tex; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", "privacy_table.tex"))
	http.ServeFile(w, r, rd.PrivacyTableTexPath)
}

// ---------------------------------------------------------------------------
// 6. Baseline vs. Grid Service Comparison (/ui/compare)
// ---------------------------------------------------------------------------

type comparePageData struct {
	ChartRows []chartPair
	basePageData
	Runs         []RunMeta
	RunAID       string
	RunBID       string
	Report       *ComparisonReport
	CompareError string
}

func (wb *Workbench) handleComparePage(w http.ResponseWriter, r *http.Request) {
	runs := wb.Runs.ListRuns()
	runAID := strings.TrimSpace(r.URL.Query().Get("runA"))
	runBID := strings.TrimSpace(r.URL.Query().Get("runB"))

	// Auto-select latest completed baseline as Run A and latest completed service as Run B when omitted.
	if runAID == "" {
		for _, m := range runs {
			if m.Status == "completed" && m.Scenario == "baseline" {
				runAID = m.RunID
				break
			}
		}
	}
	if runBID == "" {
		for _, m := range runs {
			if m.Status == "completed" && m.Scenario != "baseline" && m.RunID != runAID {
				runBID = m.RunID
				break
			}
		}
	}

	var charts []chartPair
	var report *ComparisonReport
	var cmpErr string
	if runAID != "" && runBID != "" {
		rdA, errA := wb.Runs.LoadRun(runAID)
		rdB, errB := wb.Runs.LoadRun(runBID)
		switch {
		case errA != nil:
			cmpErr = errA.Error()
		case errB != nil:
			cmpErr = errB.Error()
		default:
			rep, err := CompareRuns(rdA, rdB)
			if err != nil {
				cmpErr = err.Error()
			} else {
				charts, err = alignedCharts(rep, rdA, rdB)
				if err != nil {
					cmpErr = err.Error()
				} else {
					report = rep
				}
			}
		}
	}

	data := comparePageData{
		basePageData: wb.newBaseData(
			r,
			"compare",
			"Baseline vs. Grid Service Comparison",
			"Apples-to-apples OpenDSS voltage, feeder loss, compliance, HTTP p95 latency, and IEEE 2030.5 settlement comparison.",
		),
		Runs:   runs,
		RunAID: runAID,
		RunBID: runBID,
		Report: report, ChartRows: charts,
		CompareError: cmpErr,
	}
	wb.renderPage(w, "compare", data)
}

func (wb *Workbench) handleCompareExportCSV(w http.ResponseWriter, r *http.Request) {
	runAID := r.URL.Query().Get("runA")
	runBID := r.URL.Query().Get("runB")
	rdA, errA := wb.Runs.LoadRun(runAID)
	rdB, errB := wb.Runs.LoadRun(runBID)
	if errA != nil || errB != nil {
		http.Error(w, "both runA and runB must be valid completed runs", http.StatusBadRequest)
		return
	}
	rep, err := CompareRuns(rdA, rdB)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	csvBytes, err := ExportComparisonCSV(rep)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	filename := fmt.Sprintf("compare_%s_vs_%s.csv", runAID, runBID)
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(csvBytes)
}

// The plotting script prefers CSV order and otherwise generates missing
// privacy reports. Give it immutable, time-aligned inputs in a private directory.
func stagePlotInput(root string, d *RunDetail, rows []AlignedStepRow) (string, error) {
	dir := filepath.Join(root, d.Meta.RunID)
	if err := os.Mkdir(dir, 0700); err != nil {
		return "", err
	}
	steps, err := intervals(d.Summary)
	if err != nil {
		return "", err
	}
	byTime := make(map[string]interval, len(steps))
	for _, step := range steps {
		byTime[step.ISOTime] = step
	}
	var bill, ppy float64
	aligned := make([]StepRecord, 0, len(rows))
	for i, row := range rows {
		cur := byTime[row.ISOTimeA]
		bill += cur.bill
		ppy += cur.ppy
		step := cur.StepRecord
		step.Step = i
		step.CumulativeBillCreditUSD = bill
		step.CumulativePPYCreditUSD = ppy
		aligned = append(aligned, step)
	}
	summary := RunSummary{Scenario: d.Meta.Scenario, Feeder: d.Summary.Feeder, StepSeconds: d.Summary.StepSeconds, Steps: len(aligned), StepRecords: aligned}
	if err := writeJSONArtifact(dir, "plot_summary.json", summary); err != nil {
		return "", err
	}
	for name, path := range map[string]string{"privacy_report.json": d.PrivacyReportPath, "traffic_stats.json": d.TrafficStatsPath} {
		data := []byte("{}")
		if path != "" {
			data, err = os.ReadFile(path)
			if err != nil {
				return "", err
			}
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			return "", err
		}
	}
	return dir, nil
}

func writeFigureZIP(w io.Writer, files []string) (err error) {
	zw := zip.NewWriter(w)
	defer func() { err = errors.Join(err, zw.Close()) }()
	for _, path := range files {
		out, err := zw.Create(filepath.Base(path))
		if err != nil {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, f)
		if err := errors.Join(copyErr, f.Close()); err != nil {
			return err
		}
	}
	return nil
}

func (wb *Workbench) handleCompareExportFigures(w http.ResponseWriter, r *http.Request) {
	a, err := wb.Runs.LoadRun(r.URL.Query().Get("runA"))
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	b, err := wb.Runs.LoadRun(r.URL.Query().Get("runB"))
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	rep, err := CompareRuns(a, b)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	if b.Privacy == nil {
		http.Error(w, "Run B needs a completed privacy report. Check privacy analysis on the Runs page.", 409)
		return
	}
	if rep.SettledCreditUSDA == nil || rep.SettledCreditUSDB == nil {
		http.Error(w, "Batched settlement requires a full matching window to plot credit.", 409)
		return
	}
	if rep.VoltageObservations != len(rep.AlignedSteps) {
		http.Error(w, "Cannot plot a voltage comparison with missing intervals.", 409)
		return
	}
	root, err := os.MkdirTemp("", "egot-"+a.Meta.RunID+"-"+b.Meta.RunID+"-")
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	defer os.RemoveAll(root)
	dirA, err := stagePlotInput(root, a, rep.AlignedSteps)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	dirB, err := stagePlotInput(root, b, rep.AlignedSteps)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	figDir := filepath.Join(root, "figures")
	if err := os.Mkdir(figDir, 0700); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	_, err = runPython(ctx, wb.opts.RepoRoot, filepath.Join(wb.opts.RepoRoot, "scripts", "generate_dissertation_plots.py"),
		"--baseline", dirA, "--service", dirB, "--out-dir", figDir)
	if err != nil {
		http.Error(w, "generate comparison figures: "+err.Error(), 500)
		return
	}
	var files []string
	for _, name := range []string{"voltage_losses_comparison", "energy_settlement", "protocol_overhead", "privacy_analysis"} {
		for _, ext := range []string{".png", ".eps"} {
			files = append(files, filepath.Join(figDir, name+ext))
		}
	}
	if b.PrivacyTableTexPath != "" {
		files = append(files, b.PrivacyTableTexPath)
	}
	for _, path := range files {
		if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			http.Error(w, "missing or invalid figure artifact "+filepath.Base(path), 500)
			return
		}
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", "latex_figures_"+a.Meta.RunID+"_vs_"+b.Meta.RunID+".zip"))
	if err := writeFigureZIP(w, files); err != nil {
		slog.Error("stream comparison ZIP", "error", err)
		panic(http.ErrAbortHandler)
	}
}
