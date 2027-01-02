package webui

import (
	"bufio"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxObjectBytes = 256 << 20
	maxDownloads   = 4
	maxJobs        = 64
	// DefaultSmartDSBaseURL is the public unsigned OEDI Data Lake S3 endpoint.
	DefaultSmartDSBaseURL = "https://oedi-data-lake.s3.amazonaws.com"
	// SmartDSRootPrefix is the allowed top-level S3 prefix for all SMART-DS browsing/downloads.
	SmartDSRootPrefix = "SMART-DS/v1.0/"
	// SmartDSUserGuideKey is the S3 key for the SMART-DS model selection README.
	SmartDSUserGuideKey = "SMART-DS/v1.0/User_Guide/Readme.md"
)

var (
	ErrDuplicateDownload = errors.New("a download is already active at this destination")
	ErrDownloadBusy      = errors.New("download slots full, retry when a job finishes")
	loadShapeFileRefRe   = regexp.MustCompile(`(?i)\bfile\s*=\s*("[^"]+"|'[^']+'|[^\s\)\],;]+)`)
	safeProfileCSVRe     = regexp.MustCompile(`(?i)^[a-z0-9._-]+\.csv$`)
)

// S3ListBucketResult models the standard AWS S3 ListObjectsV2 XML response.
type S3ListBucketResult struct {
	XMLName               xml.Name         `xml:"ListBucketResult"`
	Name                  string           `xml:"Name"`
	Prefix                string           `xml:"Prefix"`
	KeyCount              int              `xml:"KeyCount"`
	MaxKeys               int              `xml:"MaxKeys"`
	Delimiter             string           `xml:"Delimiter"`
	IsTruncated           bool             `xml:"IsTruncated"`
	NextContinuationToken string           `xml:"NextContinuationToken"`
	Contents              []S3Object       `xml:"Contents"`
	CommonPrefixes        []S3CommonPrefix `xml:"CommonPrefixes"`
}

// S3Object represents a single object entry in ListObjectsV2 XML.
type S3Object struct {
	Key          string `xml:"Key"`
	ETag         string `xml:"ETag"`
	LastModified string `xml:"LastModified"`
	Size         int64  `xml:"Size"`
}

// S3CommonPrefix represents a virtual directory prefix in ListObjectsV2 XML.
type S3CommonPrefix struct {
	Prefix string `xml:"Prefix"`
}

// BrowseFolder represents a navigable S3 folder prefix in the UI.
type BrowseFolder struct {
	Name   string `json:"name"`
	Prefix string `json:"prefix"`
}

// BrowseFile represents an S3 file object in the UI.
type BrowseFile struct {
	Name         string `json:"name"`
	Key          string `json:"key"`
	ETag         string `json:"etag,omitempty"`
	Size         int64  `json:"size"`
	HumanSize    string `json:"human_size"`
	LastModified string `json:"last_modified"`
}

// Breadcrumb represents one segment in the S3 prefix navigation trail.
type Breadcrumb struct {
	Label  string `json:"label"`
	Prefix string `json:"prefix"`
}

// S3BrowseResult is returned when browsing a SMART-DS S3 prefix.
type S3BrowseResult struct {
	Prefix         string         `json:"prefix"`
	ParentPrefix   string         `json:"parent_prefix"`
	Breadcrumbs    []Breadcrumb   `json:"breadcrumbs"`
	Folders        []BrowseFolder `json:"folders"`
	Files          []BrowseFile   `json:"files"`
	HasMasterDSS   bool           `json:"has_master_dss"`
	SuggestedLabel string         `json:"suggested_label"`
}

// DownloadJob tracks progress for an asynchronous SMART-DS feeder + profile download.
type DownloadJob struct {
	ID                string    `json:"id"`
	Prefix            string    `json:"prefix"`
	DestDir           string    `json:"dest_dir"`
	LocalMasterDSS    string    `json:"local_master_dss"`
	Status            string    `json:"status"` // "running", "completed", "failed"
	Error             string    `json:"error,omitempty"`
	FilesTotal        int       `json:"files_total"`
	FilesCompleted    int       `json:"files_completed"`
	ProfilesTotal     int       `json:"profiles_total"`
	ProfilesCompleted int       `json:"profiles_completed"`
	BytesTotal        int64     `json:"bytes_total"`
	BytesDownloaded   int64     `json:"bytes_downloaded"`
	StartedAt         time.Time `json:"started_at"`
	FinishedAt        time.Time `json:"finished_at,omitempty"`
}

// SmartDSClient is an unsigned HTTP client for browsing and downloading SMART-DS
// OpenDSS feeder models from the public OEDI Data Lake S3 bucket.
type SmartDSClient struct {
	baseURL    string
	feedersDir string
	httpClient *http.Client

	guideMu    sync.RWMutex
	guideCache string

	jobsMu    sync.RWMutex
	jobs      map[string]*DownloadJob
	jobSeq    atomic.Uint64
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	transfers map[string]*objectTransfer
}

// NewSmartDSClient constructs a SmartDSClient writing downloads under feedersDir.
func NewSmartDSClient(feedersDir string, baseURL string) *SmartDSClient {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = DefaultSmartDSBaseURL
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &SmartDSClient{
		ctx:        ctx,
		cancel:     cancel,
		transfers:  make(map[string]*objectTransfer),
		baseURL:    strings.TrimRight(baseURL, "/"),
		feedersDir: feedersDir,
		httpClient: &http.Client{Timeout: 45 * time.Second},
		jobs:       make(map[string]*DownloadJob),
	}
}

// ParseS3ListXML parses an AWS S3 ListObjectsV2 XML payload.
func ParseS3ListXML(data []byte) (*S3ListBucketResult, error) {
	var out S3ListBucketResult
	if err := xml.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("parse S3 ListObjectsV2 XML: %w", err)
	}
	return &out, nil
}

// SanitizeSmartDSPrefix validates that prefix stays strictly inside SMART-DS/v1.0/.
func SanitizeSmartDSPrefix(prefix string) (string, error) {
	p := strings.TrimSpace(prefix)
	if p == "" {
		return SmartDSRootPrefix, nil
	}
	if strings.ContainsRune(p, '\\') || strings.ContainsRune(p, 0) || strings.Contains(p, ":") {
		return "", errors.New("invalid characters in S3 prefix")
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." || seg == "." {
			return "", errors.New("path traversal not permitted in S3 prefix")
		}
	}
	if !strings.HasSuffix(p, "/") {
		p += "/"
	}
	if !strings.HasPrefix(p, SmartDSRootPrefix) {
		return "", fmt.Errorf("prefix %q must start with %q", p, SmartDSRootPrefix)
	}
	return path.Clean(p) + "/", nil
}

// ValidateDownloadPath validates an S3 key and target relative destination path
// against path traversal, ensuring the resolved file resides strictly inside feedersDir.
func ValidateDownloadPath(feedersDir, s3Key, relDest string) (string, error) {
	if strings.TrimSpace(feedersDir) == "" {
		return "", errors.New("feeders directory not configured")
	}
	for _, candidate := range []string{s3Key, relDest} {
		if strings.TrimSpace(candidate) == "" {
			return "", errors.New("empty download path")
		}
		if strings.ContainsRune(candidate, 0) ||
			strings.ContainsRune(candidate, '\\') ||
			strings.Contains(candidate, ":") ||
			strings.HasPrefix(candidate, "/") {
			return "", fmt.Errorf("unsafe download path %q", candidate)
		}
		for _, seg := range strings.Split(candidate, "/") {
			if seg == "" || seg == "." || seg == ".." {
				return "", fmt.Errorf("path traversal segment in %q", candidate)
			}
		}
	}
	if !strings.HasPrefix(s3Key, SmartDSRootPrefix) {
		return "", fmt.Errorf("S3 key %q outside %s", s3Key, SmartDSRootPrefix)
	}

	absRoot, err := filepath.Abs(feedersDir)
	if err != nil {
		return "", fmt.Errorf("resolve feeders root: %w", err)
	}
	absRoot = filepath.Clean(absRoot)
	absTarget := filepath.Clean(filepath.Join(absRoot, filepath.FromSlash(relDest)))

	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil {
		return "", fmt.Errorf("check relative target: %w", err)
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("target path %q escapes feeders root", relDest)
	}
	// A pre-existing directory alias would defeat destination deduplication
	// and could move the temporary file outside the configured feeder tree.
	dir := absRoot
	parts := strings.Split(rel, string(filepath.Separator))
	for _, part := range parts[:len(parts)-1] {
		dir = filepath.Join(dir, part)
		info, err := os.Lstat(dir)
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", fmt.Errorf("invalid feeder directory %q", dir)
		}
	}
	return absTarget, nil
}

// MapSmartDSPrefixToLocalRel maps a SMART-DS feeder S3 prefix such as
// "SMART-DS/v1.0/2018/AUS/P1R/scenarios/base_timeseries/opendss/p1rhs0_1247/p1rhs0_1247--p1rdt5663/"
// to the matching relative directory under feedersDir so relative profile references
// inside LoadShapes.dss (e.g., ../../../../../profiles/<file>.csv) resolve natively
// against feeders/<year>/<region>/<subregion>/profiles/<file>.csv.
func MapSmartDSPrefixToLocalRel(prefix string) (string, error) {
	clean, err := SanitizeSmartDSPrefix(prefix)
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimSuffix(strings.TrimPrefix(clean, SmartDSRootPrefix), "/")
	if trimmed == "" {
		return "", errors.New("cannot download SMART-DS root prefix")
	}
	return trimmed, nil
}

// SmartDSSubregionRoot extracts the "<year>/<region>/<subregion>" S3 prefix and
// local relative folder from a SMART-DS feeder prefix so referenced profile CSVs
// map cleanly to feeders/<year>/<region>/<subregion>/profiles/<filename>.
func SmartDSSubregionRoot(prefix string) (s3SubregionPrefix string, localSubregionRel string, err error) {
	clean, err := SanitizeSmartDSPrefix(prefix)
	if err != nil {
		return "", "", err
	}
	trimmed := strings.TrimSuffix(strings.TrimPrefix(clean, SmartDSRootPrefix), "/")
	parts := strings.Split(trimmed, "/")
	if len(parts) < 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", "", fmt.Errorf("prefix %q does not contain <year>/<region>/<subregion>", prefix)
	}
	subRel := path.Join(parts[0], parts[1], parts[2])
	return SmartDSRootPrefix + subRel + "/", subRel, nil
}

// ParseLoadShapeProfileRefs extracts all deduplicated profile CSV filenames referenced
// via file=.../profiles/<filename> or file=profiles/<filename> inside LoadShapes.dss,
// rejecting any path-traversal or non-CSV target after the profiles/ directory.
func ParseLoadShapeProfileRefs(content string) ([]string, error) {
	seen := make(map[string]bool)
	var names []string

	scanner := bufio.NewScanner(strings.NewReader(content))
	// Allow long OpenDSS lines in large SMART-DS LoadShapes.dss files.
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "!") || strings.HasPrefix(line, "//") {
			continue
		}
		if bang := strings.IndexByte(line, '!'); bang >= 0 {
			line = line[:bang]
		}
		matches := loadShapeFileRefRe.FindAllStringSubmatch(line, -1)
		for _, m := range matches {
			if len(m) < 2 {
				continue
			}
			rawRef := strings.TrimSpace(m[1])
			rawRef = strings.Trim(rawRef, `"'`)
			if rawRef == "" {
				continue
			}
			if strings.ContainsRune(rawRef, 0) ||
				strings.ContainsRune(rawRef, '\\') ||
				strings.Contains(rawRef, ":") ||
				strings.HasPrefix(rawRef, "/") {
				return nil, fmt.Errorf("unsafe LoadShapes.dss file reference %q", rawRef)
			}

			segs := strings.Split(rawRef, "/")
			profIdx := -1
			for idx, seg := range segs {
				if seg == "" || seg == "." || seg == ".." {
					if profIdx >= 0 {
						return nil, fmt.Errorf("path traversal after profiles/ in %q", rawRef)
					}
					continue
				}
				if strings.EqualFold(seg, "profiles") {
					profIdx = idx
					break
				}
				// Non-profiles local file reference (e.g. a local file in the feeder dir);
				// ensure it contains no traversal segments after a named segment.
				for _, tail := range segs[idx:] {
					if tail == ".." || tail == "" {
						return nil, fmt.Errorf("unsafe relative path %q in LoadShapes.dss", rawRef)
					}
				}
				break
			}
			if profIdx < 0 {
				continue
			}
			rest := segs[profIdx+1:]
			if len(rest) != 1 || !safeProfileCSVRe.MatchString(rest[0]) {
				return nil, fmt.Errorf("invalid SMART-DS profile CSV reference %q", rawRef)
			}
			fname := rest[0]
			if !seen[fname] {
				seen[fname] = true
				names = append(names, fname)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan LoadShapes.dss: %w", err)
	}
	sort.Strings(names)
	return names, nil
}

// ListPrefix queries OEDI S3 ListObjectsV2 with delimiter="/" to browse folders and files.
func (c *SmartDSClient) ListPrefix(ctx context.Context, rawPrefix string) (*S3BrowseResult, error) {
	prefix, err := SanitizeSmartDSPrefix(rawPrefix)
	if err != nil {
		return nil, err
	}

	var folders []BrowseFolder
	var files []BrowseFile
	hasMaster := false
	token := ""

	for page := 0; page < 10; page++ {
		q := url.Values{}
		q.Set("list-type", "2")
		q.Set("prefix", prefix)
		q.Set("delimiter", "/")
		if token != "" {
			q.Set("continuation-token", token)
		}
		reqURL := c.baseURL + "/?" + q.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return nil, err
		}
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("query OEDI S3: %w", err)
		}
		body, readErr := readLimited(resp.Body, 8<<20)
		resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("OEDI S3 returned HTTP %d", resp.StatusCode)
		}

		parsed, err := ParseS3ListXML(body)
		if err != nil {
			return nil, err
		}
		for _, cp := range parsed.CommonPrefixes {
			name := strings.TrimSuffix(strings.TrimPrefix(cp.Prefix, prefix), "/")
			if name == "" {
				continue
			}
			folders = append(folders, BrowseFolder{
				Name:   name,
				Prefix: cp.Prefix,
			})
		}
		for _, obj := range parsed.Contents {
			if obj.Key == prefix {
				continue
			}
			name := strings.TrimPrefix(obj.Key, prefix)
			if name == "" || strings.Contains(name, "/") {
				continue
			}
			if strings.EqualFold(name, "Master.dss") {
				hasMaster = true
			}
			files = append(files, BrowseFile{
				Name:         name,
				Key:          obj.Key,
				ETag:         obj.ETag,
				Size:         obj.Size,
				HumanSize:    humanBytes(obj.Size),
				LastModified: obj.LastModified,
			})
		}

		if !parsed.IsTruncated {
			break
		}
		if parsed.NextContinuationToken == "" || page == 9 {
			return nil, errors.New("incomplete S3 listing")
		}
		token = parsed.NextContinuationToken
	}

	sort.Slice(folders, func(i, j int) bool { return folders[i].Name < folders[j].Name })
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })

	return &S3BrowseResult{
		Prefix:         prefix,
		ParentPrefix:   parentSmartDSPrefix(prefix),
		Breadcrumbs:    buildBreadcrumbs(prefix),
		Folders:        folders,
		Files:          files,
		HasMasterDSS:   hasMaster,
		SuggestedLabel: path.Base(strings.TrimSuffix(prefix, "/")),
	}, nil
}

func parentSmartDSPrefix(prefix string) string {
	if prefix == SmartDSRootPrefix {
		return ""
	}
	trimmed := strings.TrimSuffix(prefix, "/")
	idx := strings.LastIndexByte(trimmed, '/')
	if idx < 0 {
		return SmartDSRootPrefix
	}
	parent := trimmed[:idx+1]
	if !strings.HasPrefix(parent, SmartDSRootPrefix) {
		return SmartDSRootPrefix
	}
	return parent
}

func buildBreadcrumbs(prefix string) []Breadcrumb {
	crumbs := []Breadcrumb{{Label: "SMART-DS v1.0", Prefix: SmartDSRootPrefix}}
	rest := strings.TrimSuffix(strings.TrimPrefix(prefix, SmartDSRootPrefix), "/")
	if rest == "" {
		return crumbs
	}
	cur := SmartDSRootPrefix
	for _, seg := range strings.Split(rest, "/") {
		if seg == "" {
			continue
		}
		cur += seg + "/"
		crumbs = append(crumbs, Breadcrumb{Label: seg, Prefix: cur})
	}
	return crumbs
}

// FetchUserGuide downloads and caches SMART-DS/v1.0/User_Guide/Readme.md.
func (c *SmartDSClient) FetchUserGuide(ctx context.Context) (string, error) {
	c.guideMu.RLock()
	if c.guideCache != "" {
		cached := c.guideCache
		c.guideMu.RUnlock()
		return cached, nil
	}
	c.guideMu.RUnlock()

	cacheFile := filepath.Join(c.feedersDir, ".cache", "User_Guide_Readme.md")
	if data, err := os.ReadFile(cacheFile); err == nil && len(data) > 0 {
		text := string(data)
		c.guideMu.Lock()
		c.guideCache = text
		c.guideMu.Unlock()
		return text, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/"+SmartDSUserGuideKey, nil)
	if err != nil {
		return "", err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch SMART-DS User_Guide/Readme.md: %w", err)
	}
	body, readErr := readLimited(resp.Body, 2<<20)
	resp.Body.Close()
	if readErr != nil {
		return "", readErr
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("User_Guide/Readme.md returned HTTP %d", resp.StatusCode)
	}

	text := string(body)
	c.guideMu.Lock()
	c.guideCache = text
	c.guideMu.Unlock()

	if err := os.MkdirAll(filepath.Dir(cacheFile), 0o755); err == nil {
		if f, err := os.CreateTemp(filepath.Dir(cacheFile), ".guide-*"); err == nil {
			defer os.Remove(f.Name())
			_, writeErr := f.Write(body)
			if closeErr := f.Close(); writeErr == nil && closeErr == nil {
				_ = os.Rename(f.Name(), cacheFile)
			}
		}
	}
	return text, nil
}

// StartDownload launches an asynchronous background download of the selected SMART-DS
// feeder prefix (plus required parent Master.dss / Buscoords.dss / LoadShapes.dss if absent)
// into feeders/<region>/<subregion>/<feeder>/.
func (c *SmartDSClient) StartDownload(rawPrefix string) (*DownloadJob, error) {
	prefix, err := SanitizeSmartDSPrefix(rawPrefix)
	if err != nil {
		return nil, err
	}
	localRelDir, err := MapSmartDSPrefixToLocalRel(prefix)
	if err != nil {
		return nil, err
	}

	// Use the same absolute, validated destination as object transfers.
	target, err := ValidateDownloadPath(c.feedersDir, prefix+"Master.dss", path.Join(localRelDir, "Master.dss"))
	if err != nil {
		return nil, err
	}
	id := fmt.Sprintf("dl-%d", c.jobSeq.Add(1))
	job := &DownloadJob{
		ID:        id,
		Prefix:    prefix,
		DestDir:   filepath.Dir(target),
		Status:    "running",
		StartedAt: time.Now().UTC(),
	}

	c.jobsMu.Lock()
	defer c.jobsMu.Unlock()
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	var oldest *DownloadJob
	active := 0
	for _, other := range c.jobs {
		if other.Status == "running" {
			active++
			if other.DestDir == job.DestDir {
				return nil, ErrDuplicateDownload
			}
		} else if oldest == nil || other.FinishedAt.Before(oldest.FinishedAt) {
			oldest = other
		}
	}
	if active >= maxDownloads {
		return nil, ErrDownloadBusy
	}
	if len(c.jobs) >= maxJobs {
		delete(c.jobs, oldest.ID)
	}
	c.jobs[id] = job
	initial := *job
	c.wg.Go(func() { c.executeDownload(job, prefix, localRelDir) })
	return &initial, nil
}

// Close prevents new jobs and waits for active body reads and temporary files.
func (c *SmartDSClient) Close() {
	c.jobsMu.Lock()
	c.cancel()
	c.jobsMu.Unlock()
	c.wg.Wait()
	c.httpClient.CloseIdleConnections()
}

func readLimited(body io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(body, limit+1))
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("response exceeds %d bytes", limit)
	}
	return b, err
}

// GetJobs returns snapshots of all download jobs ordered newest-first.
func (c *SmartDSClient) GetJobs() []DownloadJob {
	c.jobsMu.RLock()
	defer c.jobsMu.RUnlock()
	list := make([]DownloadJob, 0, len(c.jobs))
	for _, j := range c.jobs {
		list = append(list, *j)
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].StartedAt.After(list[j].StartedAt)
	})
	return list
}

// GetJob returns a snapshot of a single download job by ID.
func (c *SmartDSClient) GetJob(id string) (DownloadJob, bool) {
	c.jobsMu.RLock()
	defer c.jobsMu.RUnlock()
	j, ok := c.jobs[id]
	if !ok {
		return DownloadJob{}, false
	}
	return *j, true
}

type downloadItem struct {
	s3Key   string
	relDest string
	size    int64
	etag    string
}

func (c *SmartDSClient) executeDownload(job *DownloadJob, prefix, localRelDir string) {
	ctx, cancel := context.WithTimeout(c.ctx, 15*time.Minute)
	defer cancel()

	fail := func(err error) {
		c.jobsMu.Lock()
		job.Status = "failed"
		job.Error = err.Error()
		job.FinishedAt = time.Now().UTC()
		c.jobsMu.Unlock()
	}

	objects, err := c.listAllRecursive(ctx, prefix)
	if err != nil {
		fail(err)
		return
	}

	items := make([]downloadItem, 0, len(objects)+3)
	presentTopFiles := make(map[string]bool)
	var totalBytes int64

	for _, obj := range objects {
		if !strings.HasPrefix(obj.Key, prefix) {
			fail(errors.New("unexpected key outside requested prefix"))
			return
		}
		relInPrefix := strings.TrimPrefix(obj.Key, prefix)
		if relInPrefix == "" || strings.HasSuffix(relInPrefix, "/") {
			continue
		}
		// Skip analysis plots/CSVs inside analysis/ subfolders so feeder downloads stay fast.
		lowRel := strings.ToLower(relInPrefix)
		if strings.HasPrefix(lowRel, "analysis/") || strings.Contains(lowRel, "/analysis/") ||
			strings.HasSuffix(lowRel, ".png") || strings.HasSuffix(lowRel, ".pdf") {
			continue
		}
		if !strings.Contains(relInPrefix, "/") {
			presentTopFiles[strings.ToLower(relInPrefix)] = true
		}
		relDest := path.Join(localRelDir, relInPrefix)
		if _, err := ValidateDownloadPath(c.feedersDir, obj.Key, relDest); err != nil {
			fail(err)
			return
		}
		items = append(items, downloadItem{
			s3Key:   obj.Key,
			relDest: relDest,
			size:    obj.Size,
			etag:    obj.ETag,
		})
		totalBytes += obj.Size
	}

	// Check parent prefix(es) up to opendss/ for required parent .dss files
	// (Master.dss, Buscoords.dss, LoadShapes.dss) if not already inside the selected prefix.
	requiredParents := []string{"Master.dss", "Buscoords.dss", "LoadShapes.dss"}
	parentPref := parentSmartDSPrefix(prefix)
	for depth := 0; depth < 2 && parentPref != "" && strings.Contains(parentPref, "/opendss/"); depth++ {
		missingAny := false
		for _, reqName := range requiredParents {
			if !presentTopFiles[strings.ToLower(reqName)] {
				missingAny = true
				break
			}
		}
		if !missingAny {
			break
		}
		parentListing, pErr := c.ListPrefix(ctx, parentPref)
		if pErr != nil {
			fail(pErr)
			return
		}
		for _, f := range parentListing.Files {
			for _, reqName := range requiredParents {
				lowReq := strings.ToLower(reqName)
				if strings.EqualFold(f.Name, reqName) && !presentTopFiles[lowReq] {
					relDest := path.Join(localRelDir, f.Name)
					if _, vErr := ValidateDownloadPath(c.feedersDir, f.Key, relDest); vErr == nil {
						presentTopFiles[lowReq] = true
						items = append(items, downloadItem{
							s3Key:   f.Key,
							relDest: relDest,
							size:    f.Size,
							etag:    f.ETag,
						})
						totalBytes += f.Size
					}
				}
			}
		}
		parentPref = parentSmartDSPrefix(parentPref)
	}

	for _, item := range items {
		if item.size < 0 || item.size > maxObjectBytes {
			fail(fmt.Errorf("invalid size for %s: %d bytes (limit %d)", item.s3Key, item.size, maxObjectBytes))
			return
		}
	}
	if len(items) == 0 {
		fail(fmt.Errorf("no OpenDSS files found under prefix %s", prefix))
		return
	}

	c.jobsMu.Lock()
	job.FilesTotal = len(items)
	job.BytesTotal = totalBytes
	c.jobsMu.Unlock()

	var masterDSSPath string
	var loadShapePaths []string
	for _, item := range items {
		targetPath, err := ValidateDownloadPath(c.feedersDir, item.s3Key, item.relDest)
		if err != nil {
			fail(err)
			return
		}
		written, err := c.downloadSingleObject(ctx, item, targetPath)
		if err != nil {
			fail(err)
			return
		}
		baseName := filepath.Base(targetPath)
		if strings.EqualFold(baseName, "Master.dss") && masterDSSPath == "" {
			masterDSSPath = targetPath
		}
		if strings.EqualFold(baseName, "LoadShapes.dss") {
			loadShapePaths = append(loadShapePaths, targetPath)
		}
		c.jobsMu.Lock()
		job.FilesCompleted++
		job.BytesDownloaded += written
		c.jobsMu.Unlock()
	}

	// Parse all downloaded LoadShapes.dss files for referenced SMART-DS profile CSVs
	// (e.g., file=../../../profiles/<filename> or file=../../../../../profiles/<filename>
	// or file=profiles/<filename>) and download them into feeders/<year>/<region>/<subregion>/profiles/<filename>.
	if len(loadShapePaths) > 0 {
		s3SubPrefix, localSubRel, subErr := SmartDSSubregionRoot(prefix)
		if subErr == nil {
			seenProfiles := make(map[string]bool)
			var profileNames []string
			for _, lsPath := range loadShapePaths {
				lsBytes, rErr := os.ReadFile(lsPath)
				if rErr != nil {
					fail(fmt.Errorf("read %s: %w", filepath.Base(lsPath), rErr))
					return
				}
				refs, pErr := ParseLoadShapeProfileRefs(string(lsBytes))
				if pErr != nil {
					fail(pErr)
					return
				}
				for _, name := range refs {
					if !seenProfiles[name] {
						seenProfiles[name] = true
						profileNames = append(profileNames, name)
					}
				}
			}
			sort.Strings(profileNames)

			if len(profileNames) > 0 {
				c.jobsMu.Lock()
				job.ProfilesTotal = len(profileNames)
				job.FilesTotal += len(profileNames)
				c.jobsMu.Unlock()

				for _, profName := range profileNames {
					profS3Key := s3SubPrefix + "profiles/" + profName
					profRelDest := path.Join(localSubRel, "profiles", profName)
					targetPath, vErr := ValidateDownloadPath(c.feedersDir, profS3Key, profRelDest)
					if vErr != nil {
						fail(vErr)
						return
					}

					written, err := c.downloadSingleObject(ctx, downloadItem{s3Key: profS3Key, size: -1}, targetPath)
					if err != nil {
						fail(err)
						return
					}
					c.jobsMu.Lock()
					job.BytesTotal += written
					job.ProfilesCompleted++
					job.FilesCompleted++
					job.BytesDownloaded += written
					c.jobsMu.Unlock()
				}
			}
		}
	}

	c.jobsMu.Lock()
	job.Status = "completed"
	job.LocalMasterDSS = masterDSSPath
	job.FinishedAt = time.Now().UTC()
	c.jobsMu.Unlock()
}

func (c *SmartDSClient) listAllRecursive(ctx context.Context, prefix string) ([]S3Object, error) {
	var all []S3Object
	token := ""
	for page := 0; page < 25; page++ {
		q := url.Values{}
		q.Set("list-type", "2")
		q.Set("prefix", prefix)
		if token != "" {
			q.Set("continuation-token", token)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("list recursive %s: %w", prefix, err)
		}
		body, readErr := readLimited(resp.Body, 16<<20)
		resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("OEDI S3 list returned HTTP %d", resp.StatusCode)
		}
		parsed, err := ParseS3ListXML(body)
		if err != nil {
			return nil, err
		}
		all = append(all, parsed.Contents...)
		if !parsed.IsTruncated {
			break
		}
		if parsed.NextContinuationToken == "" || page == 24 {
			return nil, errors.New("incomplete S3 listing")
		}
		token = parsed.NextContinuationToken
	}
	return all, nil
}

type objectTransfer struct {
	item downloadItem
	done chan struct{}
	n    int64
	err  error
}

// Different feeders may refer to the same subregion profile.
func (c *SmartDSClient) downloadSingleObject(ctx context.Context, item downloadItem, targetPath string) (int64, error) {
	c.jobsMu.Lock()
	if pending := c.transfers[targetPath]; pending != nil {
		c.jobsMu.Unlock()
		if pending.item.s3Key != item.s3Key || pending.item.etag != item.etag && item.etag != "" {
			return 0, ErrDuplicateDownload
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-pending.done:
			if item.size >= 0 && pending.n != item.size {
				return 0, errors.New("shared object size mismatch")
			}
			return pending.n, pending.err
		}
	}
	pending := &objectTransfer{item: item, done: make(chan struct{})}
	c.transfers[targetPath] = pending
	c.jobsMu.Unlock()
	pending.n, pending.err = c.fetchObject(ctx, item, targetPath)
	c.jobsMu.Lock()
	delete(c.transfers, targetPath)
	close(pending.done)
	c.jobsMu.Unlock()
	return pending.n, pending.err
}

func (c *SmartDSClient) fetchObject(ctx context.Context, item downloadItem, targetPath string) (int64, error) {
	s3Key := item.s3Key
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return 0, fmt.Errorf("mkdir %s: %w", filepath.Dir(targetPath), err)
	}
	escapedParts := strings.Split(s3Key, "/")
	for i := range escapedParts {
		escapedParts[i] = url.PathEscape(escapedParts[i])
	}
	objURL := c.baseURL + "/" + strings.Join(escapedParts, "/")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, objURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept-Encoding", "identity")
	if item.etag != "" {
		req.Header.Set("If-Match", item.etag)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("download %s: %w", s3Key, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("download %s returned HTTP %d", s3Key, resp.StatusCode)
	}

	if resp.ContentLength > maxObjectBytes || (resp.ContentLength >= 0 && item.size >= 0 && resp.ContentLength != item.size) {
		return 0, fmt.Errorf("%s: unexpected Content-Length %d", s3Key, resp.ContentLength)
	}
	etag := strings.Trim(resp.Header.Get("ETag"), "\"")
	if item.etag != "" {
		expected := strings.Trim(item.etag, "\"")
		if etag != "" && etag != expected {
			return 0, fmt.Errorf("%s: ETag changed", s3Key)
		}
		etag = expected
	}
	f, err := os.CreateTemp(filepath.Dir(targetPath), ".smartds-*.part")
	if err != nil {
		return 0, err
	}
	defer os.Remove(f.Name())
	// MD5 is only used for S3's single-part content checksum.
	md, sha := md5.New(), sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(f, md, sha), io.LimitReader(resp.Body, maxObjectBytes+1))
	closeErr := f.Close()
	if copyErr != nil {
		return 0, copyErr
	}
	if closeErr != nil {
		return 0, closeErr
	}
	if written > maxObjectBytes || item.size >= 0 && written != item.size || resp.ContentLength >= 0 && written != resp.ContentLength {
		return 0, fmt.Errorf("%s: unexpected object size %d (limit %d)", s3Key, written, maxObjectBytes)
	}
	if sum := resp.Header.Get("Content-MD5"); sum != "" && sum != base64.StdEncoding.EncodeToString(md.Sum(nil)) {
		return 0, errors.New("Content-MD5 mismatch")
	}
	if sum := resp.Header.Get("X-Amz-Checksum-Sha256"); sum != "" && resp.Header.Get("X-Amz-Checksum-Type") != "COMPOSITE" && sum != base64.StdEncoding.EncodeToString(sha.Sum(nil)) {
		return 0, errors.New("SHA-256 mismatch")
	}
	_, hexErr := hex.DecodeString(etag)
	singlePart := hexErr == nil && len(etag) == 32 && !strings.HasPrefix(resp.Header.Get("X-Amz-Server-Side-Encryption"), "aws:kms")
	if singlePart && !strings.EqualFold(etag, hex.EncodeToString(md.Sum(nil))) {
		return 0, errors.New("single-part ETag checksum mismatch")
	}
	// Profiles are discovered in LoadShapes.dss without listing metadata.
	// Chunked transport alone gives no independent evidence of their length.
	if item.size < 0 && resp.ContentLength < 0 && !singlePart && resp.Header.Get("Content-MD5") == "" &&
		(resp.Header.Get("X-Amz-Checksum-Sha256") == "" || resp.Header.Get("X-Amz-Checksum-Type") == "COMPOSITE") {
		return 0, errors.New("object lacks verifiable size or checksum")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := os.Rename(f.Name(), targetPath); err != nil {
		return 0, err
	}
	return written, nil
}

func humanBytes(b int64) string {
	switch {
	case b >= 1<<20:
		return fmt.Sprintf("%.2f MB", float64(b)/float64(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(b)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", b)
	}
}
