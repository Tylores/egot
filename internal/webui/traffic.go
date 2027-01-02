// Package webui provides an embedded local Go + HTMX workbench web UI for
// managing OpenDSS/SMART-DS feeders, DER topologies, live mTLS simulation runs,
// metadata-only IEEE 2030.5 traffic inspection, verification/settlement ledgers,
// and baseline-vs-service comparisons.
package webui

import (
	"io"
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tylores/egot/sep"
)

const (
	// DefaultTrafficCapacity bounds the in-memory protocol metadata ring buffer.
	DefaultTrafficCapacity = 2000

	// maxCapturedHeaderLen caps individual allowlisted header values so oversized
	// header values cannot smuggle payload content into the ring buffer.
	maxCapturedHeaderLen = 256
)

// Canonical ESI lifecycle phase names.
const (
	PhaseRegistration = "Registration"
	PhaseScheduling   = "Scheduling"
	PhaseOperation    = "Operation"
	PhaseVerify       = "Verify"
	PhaseSettlement   = "Settlement"
)

// AllESIPhases lists the 5 ESI lifecycle phases in canonical order.
var AllESIPhases = []string{
	PhaseRegistration,
	PhaseScheduling,
	PhaseOperation,
	PhaseVerify,
	PhaseSettlement,
}

// TrafficEntry records strictly non-payload HTTP/mTLS metadata and allowlisted
// headers for a single request handled by the mTLS egot-server listener.
// XML/JSON request and response bodies are NEVER read into or retained here.
type TrafficEntry struct {
	ID        uint64            `json:"id"`
	Timestamp time.Time         `json:"timestamp"`
	Method    string            `json:"method"`
	Path      string            `json:"path"`
	Status    int               `json:"status"`
	LatencyMs float64           `json:"latency_ms"`
	ReqBytes  int64             `json:"req_bytes"`
	RespBytes int64             `json:"resp_bytes"`
	LFDI      string            `json:"lfdi"`
	SFDI      string            `json:"sfdi"`
	Phase     string            `json:"phase"`
	Headers   map[string]string `json:"headers,omitempty"`
}

// TrafficFilter constrains entries returned by TrafficBuffer.Query.
type TrafficFilter struct {
	Phase       string // exact ESI phase (case-insensitive)
	Method      string // exact HTTP method (case-insensitive)
	StatusClass string // "2xx", "3xx", "4xx", "5xx", or exact status code
	Path        string // case-insensitive substring
	LFDI        string // case-insensitive substring against LFDI or SFDI
	Limit       int    // max entries returned (0 = all matching up to buffer capacity)
}

// PhaseStats aggregates traffic counts, latencies, and byte volumes for one ESI phase.
type PhaseStats struct {
	Phase     string  `json:"phase"`
	Count     int     `json:"count"`
	Errors    int     `json:"errors"`
	P50Ms     float64 `json:"p50_ms"`
	P95Ms     float64 `json:"p95_ms"`
	ReqBytes  int64   `json:"req_bytes"`
	RespBytes int64   `json:"resp_bytes"`
}

// TrafficSummary provides top-level and per-phase latency/volume metrics.
type TrafficSummary struct {
	TotalBuffered  int          `json:"total_buffered"`
	FilteredCount  int          `json:"filtered_count"`
	ErrorCount     int          `json:"error_count"`
	ErrorPct       float64      `json:"error_pct"`
	P50Ms          float64      `json:"p50_ms"`
	P95Ms          float64      `json:"p95_ms"`
	P99Ms          float64      `json:"p99_ms"`
	TotalReqBytes  int64        `json:"total_req_bytes"`
	TotalRespBytes int64        `json:"total_resp_bytes"`
	ByPhase        []PhaseStats `json:"by_phase"`
}

// TrafficBuffer is a thread-safe bounded ring buffer of metadata-only TrafficEntry records.
type TrafficBuffer struct {
	mu      sync.RWMutex
	entries []TrafficEntry
	cap     int
	head    int // index where next item will be written
	count   int
	nextID  uint64
	run     *RunTrafficSnapshot

	subMu sync.Mutex
	subs  map[uint64]chan TrafficEntry
	subID uint64
}

// NewTrafficBuffer allocates a bounded ring buffer (defaulting to 2,000 entries if capacity <= 0).
func NewTrafficBuffer(capacity int) *TrafficBuffer {
	if capacity <= 0 {
		capacity = DefaultTrafficCapacity
	}
	return &TrafficBuffer{
		entries: make([]TrafficEntry, capacity),
		cap:     capacity,
		subs:    make(map[uint64]chan TrafficEntry),
	}
}

// Capacity returns the maximum number of entries retained in memory.
func (tb *TrafficBuffer) Capacity() int {
	return tb.cap
}

// Clear empties all buffered traffic records.
func (tb *TrafficBuffer) Clear() {
	tb.mu.Lock()
	tb.head = 0
	tb.count = 0
	for i := range tb.entries {
		tb.entries[i] = TrafficEntry{}
	}
	tb.mu.Unlock()
}

// Record appends an entry into the bounded ring buffer and notifies live SSE subscribers.
func (tb *TrafficBuffer) Record(entry TrafficEntry) TrafficEntry {
	tb.mu.Lock()
	tb.nextID++
	entry.ID = tb.nextID
	if tb.run != nil {
		tb.run.add(entry)
	}
	tb.entries[tb.head] = entry
	tb.head = (tb.head + 1) % tb.cap
	if tb.count < tb.cap {
		tb.count++
	}
	tb.mu.Unlock()

	tb.subMu.Lock()
	for _, ch := range tb.subs {
		select {
		case ch <- entry:
		default:
			// Drop slow subscriber frame rather than blocking mTLS protocol requests.
		}
	}
	tb.subMu.Unlock()

	return entry
}

// Subscribe registers a non-blocking live channel for SSE traffic streaming.
func (tb *TrafficBuffer) Subscribe() (<-chan TrafficEntry, func()) {
	ch := make(chan TrafficEntry, 64)
	tb.subMu.Lock()
	tb.subID++
	id := tb.subID
	tb.subs[id] = ch
	tb.subMu.Unlock()

	cancel := func() {
		tb.subMu.Lock()
		if existing, ok := tb.subs[id]; ok {
			delete(tb.subs, id)
			close(existing)
		}
		tb.subMu.Unlock()
	}
	return ch, cancel
}

// Query returns matching entries ordered newest-first alongside summary aggregations
// computed over the filtered result set.
func (tb *TrafficBuffer) Query(filter TrafficFilter) ([]TrafficEntry, TrafficSummary) {
	tb.mu.RLock()
	totalBuffered := tb.count
	snapshot := make([]TrafficEntry, 0, tb.count)
	// Walk backward from newest to oldest.
	for i := 0; i < tb.count; i++ {
		idx := (tb.head - 1 - i + tb.cap) % tb.cap
		snapshot = append(snapshot, tb.entries[idx])
	}
	tb.mu.RUnlock()

	phaseFilter := strings.ToLower(strings.TrimSpace(filter.Phase))
	methodFilter := strings.ToUpper(strings.TrimSpace(filter.Method))
	statusFilter := strings.ToLower(strings.TrimSpace(filter.StatusClass))
	pathFilter := strings.ToLower(strings.TrimSpace(filter.Path))
	lfdiFilter := strings.ToLower(strings.TrimSpace(filter.LFDI))

	matched := make([]TrafficEntry, 0, len(snapshot))
	for _, e := range snapshot {
		if phaseFilter != "" && strings.ToLower(e.Phase) != phaseFilter {
			continue
		}
		if methodFilter != "" && e.Method != methodFilter {
			continue
		}
		if statusFilter != "" && !matchesStatusClass(e.Status, statusFilter) {
			continue
		}
		if pathFilter != "" && !strings.Contains(strings.ToLower(e.Path), pathFilter) {
			continue
		}
		if lfdiFilter != "" &&
			!strings.Contains(strings.ToLower(e.LFDI), lfdiFilter) &&
			!strings.Contains(strings.ToLower(e.SFDI), lfdiFilter) {
			continue
		}
		matched = append(matched, e)
	}

	summary := summarizeTraffic(totalBuffered, matched)
	if filter.Limit > 0 && len(matched) > filter.Limit {
		matched = matched[:filter.Limit]
	}
	return matched, summary
}

func matchesStatusClass(code int, cls string) bool {
	switch cls {
	case "2xx":
		return code >= 200 && code < 300
	case "3xx":
		return code >= 300 && code < 400
	case "4xx":
		return code >= 400 && code < 500
	case "5xx":
		return code >= 500 && code < 600
	case "err", "error", "4xx/5xx":
		return code >= 400
	default:
		return true
	}
}

func summarizeTraffic(totalBuffered int, entries []TrafficEntry) TrafficSummary {
	sum := TrafficSummary{
		TotalBuffered: totalBuffered,
		FilteredCount: len(entries),
		ByPhase:       make([]PhaseStats, 0, len(AllESIPhases)),
	}

	allLats := make([]float64, 0, len(entries))
	phaseLats := make(map[string][]float64, len(AllESIPhases))
	phaseMap := make(map[string]*PhaseStats, len(AllESIPhases))
	for _, p := range AllESIPhases {
		phaseMap[p] = &PhaseStats{Phase: p}
	}

	for _, e := range entries {
		allLats = append(allLats, e.LatencyMs)
		sum.TotalReqBytes += e.ReqBytes
		sum.TotalRespBytes += e.RespBytes
		isErr := e.Status >= 400
		if isErr {
			sum.ErrorCount++
		}

		ps, ok := phaseMap[e.Phase]
		if !ok {
			ps = &PhaseStats{Phase: e.Phase}
			phaseMap[e.Phase] = ps
		}
		ps.Count++
		if isErr {
			ps.Errors++
		}
		ps.ReqBytes += e.ReqBytes
		ps.RespBytes += e.RespBytes
		phaseLats[e.Phase] = append(phaseLats[e.Phase], e.LatencyMs)
	}

	if len(entries) > 0 {
		sum.ErrorPct = math.Round((float64(sum.ErrorCount)/float64(len(entries)))*10000.0) / 100.0
	}
	sort.Float64s(allLats)
	sum.P50Ms = percentileSorted(allLats, 50)
	sum.P95Ms = percentileSorted(allLats, 95)
	sum.P99Ms = percentileSorted(allLats, 99)

	for _, p := range AllESIPhases {
		ps := phaseMap[p]
		lats := phaseLats[p]
		sort.Float64s(lats)
		ps.P50Ms = percentileSorted(lats, 50)
		ps.P95Ms = percentileSorted(lats, 95)
		sum.ByPhase = append(sum.ByPhase, *ps)
	}

	return sum
}

func percentileSorted(sorted []float64, pct float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil((pct/100.0)*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return math.Round(sorted[idx]*1000.0) / 1000.0
}

// LatencyDistribution uses the worker's inclusive microsecond upper bounds.
type LatencyDistribution struct {
	Histogram map[int64]int `json:"latency_us"`
	MaxMs     *float64      `json:"max_ms"`
	P50Ms     *float64      `json:"p50_ms"`
	P95Ms     *float64      `json:"p95_ms"`
	P99Ms     *float64      `json:"p99_ms"`
}

func (d *LatencyDistribution) record(ms float64) {
	if ms < 0 || math.IsNaN(ms) || math.IsInf(ms, 0) || ms > float64(math.MaxInt64)/1e6 {
		return
	}
	us := int64(math.Ceil(ms * 1000))
	width := int64(1)
	for us/width >= 1000 {
		width *= 10
	}
	if d.Histogram == nil {
		d.Histogram = make(map[int64]int)
	}
	d.Histogram[(us+width-1)/width*width]++
	if d.MaxMs == nil || ms > *d.MaxMs {
		d.MaxMs = &ms
	}
}

// Do not estimate percentiles from incomplete histograms or per-step quantiles.
func (d *LatencyDistribution) summarize(requests int) {
	d.P50Ms, d.P95Ms, d.P99Ms = nil, nil, nil
	if requests <= 0 {
		return
	}
	var edges []int64
	total := 0
	for edge, n := range d.Histogram {
		if n < 0 || edge < 0 || n > requests-total {
			return
		}
		total += n
		edges = append(edges, edge)
	}
	if total != requests {
		return
	}
	slices.Sort(edges)
	rank := func(pct int) *float64 {
		target := (requests*pct + 99) / 100
		for _, edge := range edges {
			target -= d.Histogram[edge]
			if target <= 0 {
				ms := float64(edge) / 1000
				if d.MaxMs != nil {
					ms = min(ms, *d.MaxMs)
				}
				return &ms
			}
		}
		return nil
	}
	d.P50Ms, d.P95Ms, d.P99Ms = rank(50), rank(95), rank(99)
}

type RunPhaseTrafficSnapshot struct {
	LatencyDistribution
	Phase           string         `json:"phase"`
	Requests        int            `json:"requests"`
	Errors          int            `json:"errors"`
	ReqBytes        int64          `json:"req_bytes"`
	RespBytes       int64          `json:"resp_bytes"`
	TotalBytes      int64          `json:"total_bytes"`
	UniqueEndpoints int            `json:"unique_endpoints"`
	Endpoints       map[string]int `json:"endpoints"`
	EndpointErrors  map[string]int `json:"endpoint_errors"`
}

type RunTrafficSnapshot struct {
	Synthetic        bool `json:"synthetic,omitempty"`
	EndpointOverflow int  `json:"endpoint_overflow_requests"`
	LatencyDistribution
	RunID         string                              `json:"run_id"`
	Source        string                              `json:"source"`
	CapturedAt    string                              `json:"captured_at"`
	TotalRequests int                                 `json:"total_requests"`
	TotalErrors   int                                 `json:"total_errors"`
	ErrorPct      float64                             `json:"error_pct"`
	ReqBytes      int64                               `json:"req_bytes"`
	RespBytes     int64                               `json:"resp_bytes"`
	TotalBytes    int64                               `json:"total_bytes"`
	ByPhase       map[string]*RunPhaseTrafficSnapshot `json:"by_phase"`
	RingCapacity  int                                 `json:"ring_capacity"`
	RingRetained  int                                 `json:"ring_retained"`
	RingTruncated bool                                `json:"ring_truncated"`
	firstID       uint64
}

// Worker snapshots can contain one global histogram or disjoint phase histograms.
func (s *RunTrafficSnapshot) summarize() {
	if len(s.Histogram) == 0 {
		s.Histogram = make(map[int64]int)
		for _, phase := range s.ByPhase {
			if phase == nil {
				continue
			}
			for edge, n := range phase.Histogram {
				s.Histogram[edge] += n
			}
		}
	}
	s.LatencyDistribution.summarize(s.TotalRequests)
}

func newSnapshot(id, source string, capacity int) *RunTrafficSnapshot {
	s := &RunTrafficSnapshot{RunID: id, Source: source, RingCapacity: capacity, ByPhase: make(map[string]*RunPhaseTrafficSnapshot)}
	for _, ph := range AllESIPhases {
		s.ByPhase[ph] = &RunPhaseTrafficSnapshot{Phase: ph, Endpoints: make(map[string]int), EndpointErrors: make(map[string]int)}
	}
	return s
}

func (s *RunTrafficSnapshot) add(e TrafficEntry) {
	ph := s.ByPhase[e.Phase]
	if ph == nil {
		ph = s.ByPhase[InferESIPhase(e.Method, e.Path)]
	}
	key := strings.TrimSpace(e.Method + " " + NormalizeEndpointPattern(e.Path))
	if _, known := ph.Endpoints[key]; !known && len(ph.Endpoints) >= 1024 {
		s.EndpointOverflow++
		key = "other"
	}
	ph.Endpoints[key]++
	ph.Requests++
	s.TotalRequests++
	if e.Status >= 400 {
		ph.Errors++
		s.TotalErrors++
		ph.EndpointErrors[key]++
	}
	s.ReqBytes += e.ReqBytes
	s.RespBytes += e.RespBytes
	ph.ReqBytes += e.ReqBytes
	ph.RespBytes += e.RespBytes
	s.record(e.LatencyMs)
	ph.record(e.LatencyMs)
}

func (s *RunTrafficSnapshot) finish() {
	s.CapturedAt = time.Now().UTC().Format(time.RFC3339)
	s.TotalBytes = s.ReqBytes + s.RespBytes
	if s.TotalRequests > 0 {
		s.ErrorPct = 100 * float64(s.TotalErrors) / float64(s.TotalRequests)
	}
	s.summarize()
	for _, ph := range s.ByPhase {
		ph.TotalBytes = ph.ReqBytes + ph.RespBytes
		ph.UniqueEndpoints = len(ph.Endpoints)
		ph.summarize(ph.Requests)
	}
}

// The accumulator covers all server requests completed during this run.
// Clearing or wrapping the interactive ring only changes its retention metadata.
func (tb *TrafficBuffer) beginRun(id string) {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	tb.run = newSnapshot(id, "server_run_window", tb.cap)
	tb.run.firstID = tb.nextID + 1
}

func (tb *TrafficBuffer) endRun() *RunTrafficSnapshot {
	tb.mu.Lock()
	s := tb.run
	tb.run = nil
	for i := 0; i < tb.count; i++ {
		if tb.entries[(tb.head-1-i+tb.cap)%tb.cap].ID >= s.firstID {
			s.RingRetained++
		}
	}
	tb.mu.Unlock()
	s.RingTruncated = s.RingRetained < s.TotalRequests
	s.finish()
	return s
}

// NormalizeEndpointPattern replaces per-device SFDI/MUP path segments with template
// placeholders so endpoint hit counts reflect distinct SEP2 route patterns.
func NormalizeEndpointPattern(rawPath string) string {
	p := rawPath
	if q := strings.IndexByte(p, '?'); q >= 0 {
		p = p[:q]
	}
	p = strings.TrimSpace(p)
	if p == "" || p == "/" {
		return "/"
	}
	parts := strings.Split(strings.Trim(p, "/"), "/")
	if len(parts) >= 2 {
		switch strings.ToLower(parts[0]) {
		case "edev", "bill", "ppy":
			parts[1] = "{id}"
		case "mup":
			parts[1] = "{mup_id}"
		}
	}
	return "/" + strings.Join(parts, "/")
}

// SnapshotSince is a best-effort interactive view of retained traffic.
func (tb *TrafficBuffer) SnapshotSince(since time.Time, runID string) RunTrafficSnapshot {
	s := newSnapshot(runID, "inspector_ring", tb.cap)
	tb.mu.RLock()
	for i := 0; i < tb.count; i++ {
		e := tb.entries[(tb.head-1-i+tb.cap)%tb.cap]
		if !e.Timestamp.Before(since) {
			s.add(e)
		}
	}
	s.RingTruncated = tb.nextID > uint64(tb.count)
	tb.mu.RUnlock()
	s.RingRetained = s.TotalRequests
	s.finish()
	return *s
}

// InferESIPhase maps an IEEE 2030.5 or operator HTTP method + path to one of the
// 5 canonical ESI lifecycle phases (Registration, Scheduling, Operation, Verify, Settlement).
func InferESIPhase(method, rawPath string) string {
	p := rawPath
	if q := strings.IndexByte(p, '?'); q >= 0 {
		p = p[:q]
	}
	p = strings.TrimSpace(p)
	if p == "" {
		return PhaseRegistration
	}
	low := strings.ToLower(p)
	m := strings.ToUpper(method)

	// 5. Settlement: TariffProfile, Bill, Prepayment, and /operator/settlement
	if low == "/tp" || strings.HasPrefix(low, "/tp/") ||
		low == "/bill" || strings.HasPrefix(low, "/bill/") ||
		low == "/ppy" || strings.HasPrefix(low, "/ppy/") ||
		low == "/operator/settlement" {
		return PhaseSettlement
	}

	// 4. Verify: MirrorMeterReading telemetry (/mup/{id}/mr or POST /mup/{id}) and ResponseSet (/rsps)
	if low == "/rsps" || strings.HasPrefix(low, "/rsps/") {
		return PhaseVerify
	}
	if strings.HasPrefix(low, "/mup/") && len(strings.TrimPrefix(low, "/mup/")) > 0 {
		if strings.HasSuffix(low, "/mr") || m == http.MethodPost || m == http.MethodPut {
			return PhaseVerify
		}
	}

	// 2. Scheduling: FlowReservationRequest (/frq), LoadShedAvailability (/lsl),
	// DERCurves (/dc), and operator scheduling/DR/clock endpoints
	if low == "/frq" || strings.HasPrefix(low, "/frq/") || strings.HasSuffix(low, "/frq") ||
		strings.Contains(low, "/lsl") ||
		strings.Contains(low, "/dc/") || strings.HasSuffix(low, "/dc") ||
		low == "/operator/schedule" || low == "/operator/dr" || low == "/operator/clock" {
		return PhaseScheduling
	}

	// 3. Operation: FlowReservationResponse (/frp), active DERControl / DERProgram, DR EndDeviceControl
	if low == "/frp" || strings.HasPrefix(low, "/frp/") || strings.HasSuffix(low, "/frp") ||
		low == "/dr" || strings.HasPrefix(low, "/dr/") ||
		low == "/derp" || strings.HasPrefix(low, "/derp/") ||
		low == "/der" || strings.HasPrefix(low, "/der/") {
		return PhaseOperation
	}

	// 1. Registration: /dcap, /tm, /edev, /edev/{id}/rg, /edev/{id}/der, /mup, /ntfy
	return PhaseRegistration
}

// Middleware wraps next (the mTLS egot-server handler) and records metadata +
// allowlisted headers into tb without buffering or inspecting request/response bodies.
func (tb *TrafficBuffer) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()

		var cr *countingReadCloser
		if r.Body != nil && r.Body != http.NoBody {
			cr = &countingReadCloser{rc: r.Body}
			r.Body = cr
		}

		cw := &countingResponseWriter{
			ResponseWriter: w,
			status:         http.StatusOK,
		}

		next.ServeHTTP(cw, r)

		elapsedMs := float64(time.Since(start)) / float64(time.Millisecond)
		var reqBytes int64
		if cr != nil {
			reqBytes = cr.BytesRead()
		}
		if reqBytes == 0 && r.ContentLength > 0 {
			reqBytes = r.ContentLength
		}

		var lfdi, sfdi string
		if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
			lfdi = sep.ComputeLFDI(r.TLS.PeerCertificates[0].Raw)
			if s, err := sep.FormatSFDI(lfdi); err == nil {
				sfdi = s
			}
		}

		headers := captureAllowlistedHeaders(r.Header, cw.Header())

		tb.Record(TrafficEntry{
			Timestamp: start.UTC(),
			Method:    r.Method,
			Path:      r.URL.Path,
			Status:    cw.status,
			LatencyMs: elapsedMs,
			ReqBytes:  reqBytes,
			RespBytes: cw.bytesWritten,
			LFDI:      lfdi,
			SFDI:      sfdi,
			Phase:     InferESIPhase(r.Method, r.URL.Path),
			Headers:   headers,
		})
	})
}

func captureAllowlistedHeaders(reqHdr, respHdr http.Header) map[string]string {
	out := make(map[string]string, 4)
	setIfPresent := func(name, val string) {
		val = strings.TrimSpace(val)
		if val == "" {
			return
		}
		if len(val) > maxCapturedHeaderLen {
			val = val[:maxCapturedHeaderLen]
		}
		out[name] = val
	}

	ct := reqHdr.Get("Content-Type")
	if ct == "" {
		ct = respHdr.Get("Content-Type")
	}
	setIfPresent("Content-Type", ct)
	setIfPresent("Accept", reqHdr.Get("Accept"))
	setIfPresent("Location", respHdr.Get("Location"))
	setIfPresent("User-Agent", reqHdr.Get("User-Agent"))

	if len(out) == 0 {
		return nil
	}
	return out
}

type countingReadCloser struct {
	rc        io.ReadCloser
	bytesRead atomic.Int64
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	n, err := c.rc.Read(p)
	if n > 0 {
		c.bytesRead.Add(int64(n))
	}
	return n, err
}

func (c *countingReadCloser) Close() error {
	return c.rc.Close()
}

func (c *countingReadCloser) BytesRead() int64 {
	return c.bytesRead.Load()
}

type countingResponseWriter struct {
	http.ResponseWriter
	status       int
	wroteHeader  bool
	bytesWritten int64
}

func (w *countingResponseWriter) WriteHeader(statusCode int) {
	if !w.wroteHeader {
		w.status = statusCode
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *countingResponseWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.wroteHeader = true
	}
	n, err := w.ResponseWriter.Write(b)
	if n > 0 {
		w.bytesWritten += int64(n)
	}
	return n, err
}

func (w *countingResponseWriter) Flush() {
	if fl, ok := w.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

func (w *countingResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
