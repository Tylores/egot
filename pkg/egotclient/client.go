// Package egotclient implements a reusable, strict IEEE 2030.5-2023 mTLS DER
// client designed to scale to 10,000+ distinct per-DER client certificates on a
// single workstation while also supporting real physical DER hardware via the
// DeviceDriver interface.
package egotclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Tylores/egot/internal/tlsutil"
	"github.com/Tylores/egot/sep"
)

// SharedTLSResources holds the single shared root CA pool and TLS 1.3 client
// session cache reused across up to 10,000+ distinct mTLS Client instances.
type SharedTLSResources struct {
	RootCAs      *x509.CertPool
	SessionCache tls.ClientSessionCache
}

// crypto/tls keys tickets by server. Resumption also restores the client
// identity, so each leaf certificate needs its own namespace in the fleet LRU.
type scopedSessionCache struct {
	cache  tls.ClientSessionCache
	prefix string
}

func (s scopedSessionCache) Get(key string) (*tls.ClientSessionState, bool) {
	return s.cache.Get(s.prefix + key)
}

func (s scopedSessionCache) Put(key string, state *tls.ClientSessionState) {
	s.cache.Put(s.prefix+key, state)
}

// NewSharedTLSResources loads the CA certificate once and creates a shared LRU
// TLS 1.3 session cache sized for fleet-scale mTLS handshakes.
func NewSharedTLSResources(caFile string, cacheCapacity int) (*SharedTLSResources, error) {
	pool, err := tlsutil.LoadRootCAs(caFile)
	if err != nil {
		return nil, err
	}
	return NewSharedTLSResourcesFromPool(pool, cacheCapacity), nil
}

// NewSharedTLSResourcesFromPool constructs SharedTLSResources from an existing
// *x509.CertPool (useful in tests and embedded callers).
func NewSharedTLSResourcesFromPool(pool *x509.CertPool, cacheCapacity int) *SharedTLSResources {
	if cacheCapacity <= 0 {
		cacheCapacity = 16384
	}
	return &SharedTLSResources{
		RootCAs:      pool,
		SessionCache: tls.NewLRUClientSessionCache(cacheCapacity),
	}
}

// ClientConfig configures a single DER's IEEE 2030.5-2023 mTLS client.
type ClientConfig struct {
	DERID             string
	BaseURL           string
	CertFile          string
	KeyFile           string
	Cert              *tls.Certificate // Optional preloaded cert (overrides CertFile/KeyFile).
	SharedTLS         *SharedTLSResources
	StepSeconds       uint32
	PostRateSeconds   uint32
	Timeout           time.Duration
	DisableKeepAlives bool
	OnRequest         func(status int, latencyMs float64)
	// OnHTTPStats receives application payload sizes (excluding headers and TLS).
	OnHTTPStats func(method, path string, status int, elapsed time.Duration, requestBytes, responseBytes int64)
}

// Client is a single DER's IEEE 2030.5-2023 mTLS client bound to one leaf
// certificate (LFDI/SFDI). Each DER gets its own Client and distinct mTLS
// identity while sharing the root CA store and TLS 1.3 session cache.
type Client struct {
	DERID    string
	LFDI     string
	SFDI     string
	SFDIUint sep.SFDIType

	baseURL     string
	httpClient  *http.Client
	transport   *http.Transport
	batcher     *MUPBatcher
	onRequest   func(status int, latencyMs float64)
	onHTTPStats func(string, string, int, time.Duration, int64, int64)

	flushMu    sync.Mutex
	retryCount int // preserve a failed POST's exact prefix until acknowledged

	mu          sync.RWMutex
	endDeviceID string
	mupID       string
}

// NewClient creates an IEEE 2030.5-2023 mTLS Client bound to one DER's leaf certificate.
func NewClient(cfg ClientConfig) (*Client, error) {
	if cfg.DERID == "" {
		return nil, fmt.Errorf("egotclient: DERID is required")
	}
	if cfg.BaseURL == "" {
		return nil, fmt.Errorf("egotclient: BaseURL is required")
	}
	if cfg.SharedTLS == nil || cfg.SharedTLS.RootCAs == nil {
		return nil, fmt.Errorf("egotclient: SharedTLS with RootCAs is required")
	}

	var cert tls.Certificate
	if cfg.Cert != nil {
		cert = *cfg.Cert
	} else {
		var err error
		cert, err = tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("egotclient: load key pair for %s: %w", cfg.DERID, err)
		}
	}
	if len(cert.Certificate) == 0 {
		return nil, fmt.Errorf("egotclient: empty certificate chain for %s", cfg.DERID)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("egotclient: parse leaf cert for %s: %w", cfg.DERID, err)
	}
	cert.Leaf = leaf

	lfdi := sep.ComputeLFDI(leaf.Raw)
	sfdiStr := sep.SFDIFromCert(leaf.Raw)
	sfdiUint, err := sep.ToSFDI(lfdi)
	if err != nil {
		return nil, fmt.Errorf("egotclient: derive SFDI for %s: %w", cfg.DERID, err)
	}

	cache := cfg.SharedTLS.SessionCache
	if cache != nil {
		cache = scopedSessionCache{cache: cache, prefix: lfdi + "|"}
	}
	tlsCfg := tlsutil.NewClientConfig(cert, cfg.SharedTLS.RootCAs, cache)

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}

	maxIdle := 1
	if cfg.DisableKeepAlives {
		maxIdle = 0
	}
	transport := &http.Transport{
		TLSClientConfig:       tlsCfg,
		TLSNextProto:          map[string]func(string, *tls.Conn) http.RoundTripper{},
		DisableKeepAlives:     cfg.DisableKeepAlives,
		MaxIdleConns:          maxIdle,
		MaxIdleConnsPerHost:   maxIdle,
		MaxConnsPerHost:       1,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
	}

	return &Client{
		DERID:       cfg.DERID,
		LFDI:        lfdi,
		SFDI:        sfdiStr,
		SFDIUint:    sfdiUint,
		baseURL:     strings.TrimRight(cfg.BaseURL, "/"),
		httpClient:  &http.Client{Transport: transport, Timeout: timeout},
		transport:   transport,
		batcher:     NewMUPBatcher(cfg.DERID, cfg.StepSeconds, cfg.PostRateSeconds),
		onRequest:   cfg.OnRequest,
		onHTTPStats: cfg.OnHTTPStats,
		endDeviceID: "1",
		mupID:       cfg.DERID,
	}, nil
}

// Batcher returns the client's staggered MUP batcher.
func (c *Client) Batcher() *MUPBatcher { return c.batcher }

// EndDeviceID returns the server-assigned EndDevice ID (default "1").
func (c *Client) EndDeviceID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.endDeviceID
}

// MUPID returns the MirrorUsagePoint ID bound to this DER.
func (c *Client) MUPID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.mupID
}

// CloseIdleConnections releases any idle TCP sockets held by this client's transport.
func (c *Client) CloseIdleConnections() {
	if c.transport != nil {
		c.transport.CloseIdleConnections()
	}
}

func (c *Client) doXML(ctx context.Context, method, path string, reqPayload any, respOut any) (int, http.Header, error) {
	var bodyReader io.Reader
	if reqPayload != nil {
		raw, err := sep.MarshalXML(reqPayload)
		if err != nil {
			return 0, nil, fmt.Errorf("marshal %s %s: %w", method, path, err)
		}
		bodyReader = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", sep.ContentType)
	if reqPayload != nil {
		req.Header.Set("Content-Type", sep.ContentType)
	}

	t0 := time.Now()
	resp, err := c.httpClient.Do(req)
	latencyMs := float64(time.Since(t0).Microseconds()) / 1000.0
	if err != nil {
		if c.onRequest != nil {
			c.onRequest(0, latencyMs)
		}
		if c.onHTTPStats != nil {
			c.onHTTPStats(method, path, 0, time.Since(t0), req.ContentLength, 0)
		}
		return 0, nil, err
	}
	defer resp.Body.Close()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	// Reach EOF for HTTP/1.1 reuse, without accepting truncated XML.
	extra, drainErr := io.Copy(io.Discard, resp.Body)
	if c.onRequest != nil {
		c.onRequest(resp.StatusCode, latencyMs)
	}
	if c.onHTTPStats != nil {
		c.onHTTPStats(method, path, resp.StatusCode, time.Since(t0), req.ContentLength, int64(len(body))+extra)
	}
	if readErr != nil {
		return resp.StatusCode, resp.Header, readErr
	}
	if drainErr != nil {
		return resp.StatusCode, resp.Header, drainErr
	}
	if extra > 0 {
		return resp.StatusCode, resp.Header, fmt.Errorf("%s %s: HTTP %d response exceeds 8 MiB", method, path, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, resp.Header, fmt.Errorf("%s %s returned HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if respOut != nil {
		if len(bytes.TrimSpace(body)) == 0 {
			if resp.StatusCode == http.StatusOK {
				return resp.StatusCode, resp.Header, fmt.Errorf("%s %s: empty HTTP 200 response", method, path)
			}
			return resp.StatusCode, resp.Header, nil
		}
		if err := xml.Unmarshal(body, respOut); err != nil {
			return resp.StatusCode, resp.Header, fmt.Errorf("unmarshal %s %s: %w", method, path, err)
		}
	}
	return resp.StatusCode, resp.Header, nil
}

// DiscoverDCAP fetches GET /dcap.
func (c *Client) DiscoverDCAP(ctx context.Context) (*sep.DeviceCapability, error) {
	var out sep.DeviceCapability
	if _, _, err := c.doXML(ctx, http.MethodGet, "/dcap", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetTime fetches GET /tm.
func (c *Client) GetTime(ctx context.Context) (*sep.Time, error) {
	var out sep.Time
	if _, _, err := c.doXML(ctx, http.MethodGet, "/tm", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RegisterEndDevice registers this DER via POST /edev and POST /edev/{id}/rg,
// returning the assigned EndDevice ID.
func (c *Client) RegisterEndDevice(ctx context.Context, postRate uint32) (string, error) {
	if postRate == 0 {
		postRate = c.batcher.PostRateSeconds()
	}
	sfdiVal := c.SFDIUint
	now := sep.TimeType(time.Now().Unix())
	edev := &sep.EndDevice{
		ExternalDevice: &sep.ExternalDevice{
			AbstractDevice: &sep.AbstractDevice{
				LFDI: sep.HexBinary160(c.LFDI),
				SFDI: &sfdiVal,
			},
			ChangedTime: &now,
			Enabled:     sep.Bool(true),
			PostRate:    postRate,
		},
	}

	_, hdrs, err := c.doXML(ctx, http.MethodPost, "/edev", edev, nil)
	if err != nil {
		return "", err
	}

	edevID := "1"
	if loc := strings.TrimSpace(hdrs.Get("Location")); loc != "" {
		parts := strings.Split(strings.Trim(loc, "/"), "/")
		if len(parts) > 0 && parts[len(parts)-1] != "" {
			edevID = parts[len(parts)-1]
		}
	}

	c.mu.Lock()
	c.endDeviceID = edevID
	c.mu.Unlock()

	pin := sep.PINType(111115)
	reg := &sep.Registration{
		DateTimeRegistered: &now,
		PIN:                &pin,
	}
	if _, _, err := c.doXML(ctx, http.MethodPost, "/edev/"+edevID+"/rg", reg, nil); err != nil {
		return edevID, err
	}
	return edevID, nil
}

// PostLoadShedAvailability posts POST /edev/{id}/lsl with sheddable power and duration.
func (c *Client) PostLoadShedAvailability(ctx context.Context, shedKW float64, durationSec uint32) error {
	if shedKW < 0 {
		shedKW = 0
	}
	lsl := &sep.LoadShedAvailability{
		AvailabilityDuration: durationSec,
		SheddablePower:       toActivePower(shedKW * 1000.0),
	}
	_, _, err := c.doXML(ctx, http.MethodPost, "/edev/"+c.EndDeviceID()+"/lsl", lsl, nil)
	return err
}

// PostFlowReservationRequest submits a Phase 2 FlowReservationRequest to /edev/{id}/frq.
func (c *Client) PostFlowReservationRequest(ctx context.Context, powerW, energyWh float64, durationSec uint32, startEpoch int64) error {
	now := sep.TimeType(startEpoch)
	if startEpoch == 0 {
		now = sep.TimeType(time.Now().Unix())
	}
	durReq := uint16(durationSec)
	if durationSec > 65535 {
		durReq = 65535
	}
	mrid := sep.NormalizeMRID(fmt.Sprintf("frq-%s-%d", c.DERID, int64(now)))
	frq := &sep.FlowReservationRequest{
		IdentifiedObject: &sep.IdentifiedObject{
			MRID: &sep.MRIDType{HexBinary128: &mrid},
		},
		CreationTime:      &now,
		DurationRequested: durReq,
		EnergyRequested:   toSignedRealEnergy(energyWh),
		IntervalRequested: &sep.DateTimeInterval{
			Duration: durationSec,
			Start:    &now,
		},
		PowerRequested: toActivePower(powerW),
		RequestStatus: &sep.RequestStatus{
			DateTime:      &now,
			RequestStatus: 0, // Requested
		},
	}
	_, _, err := c.doXML(ctx, http.MethodPost, "/edev/"+c.EndDeviceID()+"/frq", frq, nil)
	return err
}

// PollFlowReservationResponses fetches GET /edev/{id}/frp.
func (c *Client) PollFlowReservationResponses(ctx context.Context) (*sep.FlowReservationResponseList, error) {
	var out sep.FlowReservationResponseList
	if _, _, err := c.doXML(ctx, http.MethodGet, "/edev/"+c.EndDeviceID()+"/frp", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// PollDR fetches active Demand Response EndDeviceControls from GET /dr/1/actedc.
func (c *Client) PollDR(ctx context.Context) (*sep.EndDeviceControlList, error) {
	var out sep.EndDeviceControlList
	if _, _, err := c.doXML(ctx, http.MethodGet, "/dr/1/actedc", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// PollDERPrograms fetches GET /derp, GET /derp/1/actderc, and GET /derp/1/dc.
func (c *Client) PollDERPrograms(ctx context.Context) (*sep.DERProgramList, *sep.DERControlList, *sep.DERCurveList, error) {
	var derpList sep.DERProgramList
	if _, _, err := c.doXML(ctx, http.MethodGet, "/derp", nil, &derpList); err != nil {
		return nil, nil, nil, err
	}
	var actList sep.DERControlList
	if _, _, err := c.doXML(ctx, http.MethodGet, "/derp/1/actderc", nil, &actList); err != nil {
		return &derpList, nil, nil, err
	}
	var curveList sep.DERCurveList
	if _, _, err := c.doXML(ctx, http.MethodGet, "/derp/1/dc", nil, &curveList); err != nil {
		return &derpList, &actList, nil, err
	}
	return &derpList, &actList, &curveList, nil
}

// RegisterMUP registers a MirrorUsagePoint via POST /mup with the configured postRate.
func (c *Client) RegisterMUP(ctx context.Context, mupID string, postRate uint32) (string, error) {
	if mupID == "" {
		mupID = c.DERID
	}
	if postRate == 0 {
		postRate = c.batcher.PostRateSeconds()
	}
	normMRID := sep.NormalizeMRID(mupID)
	rf := sep.RoleFlagsType("00")
	mup := &sep.MirrorUsagePoint{
		UsagePointBase: &sep.UsagePointBase{
			IdentifiedObject: &sep.IdentifiedObject{
				MRID: &sep.MRIDType{HexBinary128: &normMRID},
			},
			RoleFlags:           &rf,
			ServiceCategoryKind: sep.ServiceKind(0),
			Status:              1,
		},
		DeviceLFDI: sep.HexBinary160(c.LFDI),
		PostRate:   postRate,
	}

	_, hdrs, err := c.doXML(ctx, http.MethodPost, "/mup", mup, nil)
	if err != nil {
		return "", err
	}

	resolved := normMRID
	if loc := strings.TrimSpace(hdrs.Get("Location")); loc != "" {
		parts := strings.Split(strings.Trim(loc, "/"), "/")
		if len(parts) > 0 && parts[len(parts)-1] != "" {
			resolved = parts[len(parts)-1]
		}
	}
	c.mu.Lock()
	c.mupID = resolved
	c.mu.Unlock()
	return resolved, nil
}

// PostMUPReadingSet posts a MirrorMeterReadingList containing <MirrorReadingSet>
// payloads to POST /mup/{mupID}/mr.
func (c *Client) PostMUPReadingSet(ctx context.Context, list *sep.MirrorMeterReadingList) error {
	if list == nil || len(list.MirrorMeterReading) == 0 {
		return nil
	}
	_, _, err := c.doXML(ctx, http.MethodPost, "/mup/"+c.MUPID()+"/mr", list, nil)
	return err
}

// RecordTelemetryAndMaybeFlush buffers sample locally and POSTs a batched
// <MirrorReadingSet> whenever the client's staggered postRate boundary is hit
// (or forceFinal is true).
func (c *Client) RecordTelemetryAndMaybeFlush(ctx context.Context, stepIdx int, sample TelemetrySample, forceFinal bool) (bool, int, error) {
	sent := 0
	if err := c.batcher.Add(sample); err != nil {
		// Recover a full buffer after an outage without evicting pending data.
		n, flushErr := c.FlushMUP(ctx)
		if flushErr != nil {
			return false, n, fmt.Errorf("%v: %w", err, flushErr)
		}
		sent = n
		if err := c.batcher.Add(sample); err != nil {
			return false, sent, err
		}
	}
	if c.batcher.ShouldFlush(stepIdx, forceFinal) {
		n, err := c.FlushMUP(ctx)
		sent += n
		if err != nil {
			return false, sent, err
		}
	}
	return sent > 0, sent, nil
}

// FlushMUP forces transmission of all buffered telemetry samples as a strict
// IEEE 2030.5-2023 <MirrorReadingSet> batch (e.g., right before Phase 5 settlement).
func (c *Client) FlushMUP(ctx context.Context) (int, error) {
	c.flushMu.Lock()
	defer c.flushMu.Unlock()

	// Stop at the original snapshot, even if Add runs during the POST.
	total := c.batcher.BufferedCount()
	sent := 0
	for sent < total {
		limit := total - sent
		if c.retryCount > 0 {
			limit = min(limit, c.retryCount)
		}
		list, count := c.batcher.buildPrefix(c.MUPID(), limit)
		if count == 0 {
			break
		}
		if err := c.PostMUPReadingSet(ctx, list); err != nil {
			c.retryCount = count
			return sent, err
		}
		c.retryCount = 0
		c.batcher.ClearPrefix(count)
		sent += count
	}
	return sent, nil
}

// GetBilling fetches Phase 5 settlement billing resources for this DER:
// CustomerAccount (/bill/{sfdi}), active BillingPeriods (/bill/{sfdi}/ca/1/actbp),
// and HistoricalReadings (/bill/{sfdi}/ca/1/ver).
func (c *Client) GetBilling(ctx context.Context) (*sep.CustomerAccount, *sep.BillingPeriodList, *sep.HistoricalReadingList, error) {
	owner := strconv.FormatUint(uint64(c.SFDIUint), 10)
	var acct sep.CustomerAccount
	if _, _, err := c.doXML(ctx, http.MethodGet, "/bill/"+owner, nil, &acct); err != nil {
		return nil, nil, nil, err
	}
	var bpList sep.BillingPeriodList
	if _, _, err := c.doXML(ctx, http.MethodGet, "/bill/"+owner+"/ca/1/actbp", nil, &bpList); err != nil {
		return &acct, nil, nil, err
	}
	var verList sep.HistoricalReadingList
	if _, _, err := c.doXML(ctx, http.MethodGet, "/bill/"+owner+"/ca/1/ver", nil, &verList); err != nil {
		return &acct, &bpList, nil, err
	}
	return &acct, &bpList, &verList, nil
}

// GetPrepayment fetches Phase 5 AccountBalance (/ppy/{sfdi}/ab) for this DER.
func (c *Client) GetPrepayment(ctx context.Context) (*sep.AccountBalance, error) {
	owner := strconv.FormatUint(uint64(c.SFDIUint), 10)
	var ab sep.AccountBalance
	if _, _, err := c.doXML(ctx, http.MethodGet, "/ppy/"+owner+"/ab", nil, &ab); err != nil {
		return nil, err
	}
	return &ab, nil
}

// RunControlStep executes one standalone control-and-telemetry cycle using driver:
// polls active DER/DR/FRP controls, applies them to hardware via driver.ApplyControls,
// reads telemetry via driver.ReadTelemetry, and buffers/flushes MUP readings.
func (c *Client) RunControlStep(ctx context.Context, driver DeviceDriver, stepIdx int, forceFlush bool) error {
	if driver == nil {
		return fmt.Errorf("egotclient: driver is nil")
	}

	_, actDERC, curves, err := c.PollDERPrograms(ctx)
	if err != nil {
		return err
	}
	actEDC, err := c.PollDR(ctx)
	if err != nil {
		return err
	}
	frpList, err := c.PollFlowReservationResponses(ctx)
	if err != nil {
		return err
	}

	cmd := ExtractControlCommand(frpList, actDERC, actEDC, curves)
	if err := driver.ApplyControls(ctx, cmd); err != nil {
		return err
	}
	sample, err := driver.ReadTelemetry(ctx)
	if err != nil {
		return err
	}
	_, _, err = c.RecordTelemetryAndMaybeFlush(ctx, stepIdx, sample, forceFlush)
	return err
}

// ExtractControlCommand distills IEEE 2030.5 FlowReservationResponses, DERControls,
// EndDeviceControls, and Volt-Var DERCurves into a single ControlCommand,
// selecting the most recent interval when epoch == 0.
func ExtractControlCommand(
	frps *sep.FlowReservationResponseList,
	dercs *sep.DERControlList,
	edcs *sep.EndDeviceControlList,
	curves *sep.DERCurveList,
) ControlCommand {
	return ExtractControlCommandForEpoch(frps, dercs, edcs, curves, 0)
}

// ExtractControlCommandForEpoch distills IEEE 2030.5 controls active at
// stepEpoch (falling back to the latest interval when stepEpoch == 0).
func ExtractControlCommandForEpoch(
	frps *sep.FlowReservationResponseList,
	dercs *sep.DERControlList,
	edcs *sep.EndDeviceControlList,
	curves *sep.DERCurveList,
	stepEpoch int64,
) ControlCommand {
	cmd := ControlCommand{}

	intervalMatches := func(iv *sep.DateTimeInterval) (bool, int64) {
		if iv == nil || iv.Start == nil {
			return stepEpoch == 0, 0
		}
		st := int64(*iv.Start)
		dur := int64(iv.Duration)
		if stepEpoch == 0 {
			return true, st
		}
		if st == stepEpoch || (dur > 0 && st <= stepEpoch && stepEpoch < st+dur) {
			return true, st
		}
		return false, st
	}

	inactive := func(event *sep.Event) bool {
		return event != nil && event.EventStatus != nil && event.EventStatus.CurrentStatus >= 2
	}

	if frps != nil {
		var bestStart int64 = math.MinInt64
		for _, frp := range frps.FlowReservationResponse {
			if frp == nil || inactive(frp.Event) {
				continue
			}
			cmd.FlowResponses = append(cmd.FlowResponses, frp)
			if frp.PowerAvailable == nil {
				continue
			}
			var iv *sep.DateTimeInterval
			if frp.Event != nil {
				iv = frp.Event.Interval
			}
			ok, st := intervalMatches(iv)
			if !ok {
				continue
			}
			if !cmd.HasPower || st >= bestStart {
				bestStart = st
				watts := float64(frp.PowerAvailable.Value) * math.Pow10(int(frp.PowerAvailable.Multiplier))
				cmd.PowerKW = watts / 1000.0
				cmd.HasPower = true
			}
		}
	}
	if dercs != nil {
		var bestStart int64 = math.MinInt64
		hasDERCPower := false
		for _, ctrl := range dercs.DERControl {
			if ctrl == nil || (ctrl.RandomizableEvent != nil && inactive(ctrl.Event)) {
				continue
			}
			cmd.DERControls = append(cmd.DERControls, ctrl)
			if ctrl.DERControlBase == nil || ctrl.DERControlBase.OpModTargetW == nil || ctrl.DERControlBase.OpModTargetW.ActivePower == nil {
				continue
			}
			var iv *sep.DateTimeInterval
			if ctrl.RandomizableEvent != nil && ctrl.RandomizableEvent.Event != nil {
				iv = ctrl.RandomizableEvent.Event.Interval
			}
			ok, st := intervalMatches(iv)
			if !ok {
				continue
			}
			if !cmd.HasPower || (hasDERCPower && st >= bestStart) {
				bestStart = st
				hasDERCPower = true
				ap := ctrl.DERControlBase.OpModTargetW.ActivePower
				watts := float64(ap.Value) * math.Pow10(int(ap.Multiplier))
				cmd.PowerKW = watts / 1000.0
				cmd.HasPower = true
			}
		}
	}
	if edcs != nil {
		for _, edc := range edcs.EndDeviceControl {
			if edc == nil || (edc.RandomizableEvent != nil && inactive(edc.Event)) {
				continue
			}
			cmd.EndDeviceControls = append(cmd.EndDeviceControls, edc)
			var iv *sep.DateTimeInterval
			if edc.RandomizableEvent != nil && edc.RandomizableEvent.Event != nil {
				iv = edc.RandomizableEvent.Event.Interval
			}
			if ok, _ := intervalMatches(iv); ok {
				cmd.ShedActive = true
			}
		}
	}
	if curves != nil {
		for _, dc := range curves.DERCurve {
			if dc != nil && dc.CurveType != nil && uint8(*dc.CurveType) == 11 {
				xScale := math.Pow10(int(dc.XMultiplier)) / 100.0 // % of nominal V -> pu
				yScale := math.Pow10(int(dc.YMultiplier)) / 100.0 // % of rated var -> pu
				pts := make([][2]float64, 0, len(dc.CurveData))
				for _, pt := range dc.CurveData {
					if pt != nil {
						pts = append(pts, [2]float64{float64(pt.Xvalue) * xScale, float64(pt.Yvalue) * yScale})
					}
				}
				cmd.VoltVarCurve = pts
				break
			}
		}
	}
	return cmd
}

func toActivePower(watts float64) *sep.ActivePower {
	mult := int8(0)
	scaled := math.Round(watts)
	for math.Abs(scaled) > 32767 && mult < 6 {
		mult++
		scaled = math.Round(watts / math.Pow10(int(mult)))
	}
	if scaled > 32767 {
		scaled = 32767
	} else if scaled < -32768 {
		scaled = -32768
	}
	return &sep.ActivePower{
		Multiplier: sep.PowerOfTenMultiplierType(mult),
		Value:      int16(scaled),
	}
}

func toSignedRealEnergy(wh float64) *sep.SignedRealEnergy {
	return &sep.SignedRealEnergy{
		Multiplier: sep.PowerOfTenMultiplierType(0),
		Value:      int64(math.Round(wh)),
	}
}
