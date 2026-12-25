package webui

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultSmartDSBaseURL is the public unsigned OEDI Data Lake S3 endpoint.
	DefaultSmartDSBaseURL = "https://oedi-data-lake.s3.amazonaws.com"
	// SmartDSRootPrefix is the allowed top-level S3 prefix for all SMART-DS browsing/downloads.
	SmartDSRootPrefix = "SMART-DS/v1.0/"
	// SmartDSUserGuideKey is the S3 key for the SMART-DS model selection README.
	SmartDSUserGuideKey = "SMART-DS/v1.0/User_Guide/Readme.md"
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

// DownloadJob tracks progress for an asynchronous SMART-DS feeder download.
type DownloadJob struct {
	ID              string    `json:"id"`
	Prefix          string    `json:"prefix"`
	DestDir         string    `json:"dest_dir"`
	LocalMasterDSS  string    `json:"local_master_dss"`
	Status          string    `json:"status"` // "running", "completed", "failed"
	Error           string    `json:"error,omitempty"`
	FilesTotal      int       `json:"files_total"`
	FilesCompleted  int       `json:"files_completed"`
	BytesTotal      int64     `json:"bytes_total"`
	BytesDownloaded int64     `json:"bytes_downloaded"`
	StartedAt       time.Time `json:"started_at"`
	FinishedAt      time.Time `json:"finished_at,omitempty"`
}

// SmartDSClient is an unsigned HTTP client for browsing and downloading SMART-DS
// OpenDSS feeder models from the public OEDI Data Lake S3 bucket.
type SmartDSClient struct {
	baseURL    string
	feedersDir string
	httpClient *http.Client

	guideMu    sync.RWMutex
	guideCache string

	jobsMu  sync.RWMutex
	jobs    map[string]*DownloadJob
	jobSeq  atomic.Uint64
}

// NewSmartDSClient constructs a SmartDSClient writing downloads under feedersDir.
func NewSmartDSClient(feedersDir string, baseURL string) *SmartDSClient {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = DefaultSmartDSBaseURL
	}
	return &SmartDSClient{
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
	return p, nil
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
	return absTarget, nil
}

// MapSmartDSPrefixToLocalRel maps a SMART-DS feeder S3 prefix such as
// "SMART-DS/v1.0/2018/AUS/P1R/scenarios/base_timeseries/opendss/p1rhs0_1247/p1rhs0_1247--p1rdt5663/"
// to a clean local relative folder "<region>/<subregion>/<feeder>" under feedersDir.
func MapSmartDSPrefixToLocalRel(prefix string) (string, error) {
	clean, err := SanitizeSmartDSPrefix(prefix)
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimSuffix(strings.TrimPrefix(clean, SmartDSRootPrefix), "/")
	if trimmed == "" {
		return "", errors.New("cannot download SMART-DS root prefix")
	}
	parts := strings.Split(trimmed, "/")
	// Standard SMART-DS layout: <year>/<region>/<subregion>/scenarios/<scenario>/opendss/<substation>[/<feeder>]
	if len(parts) >= 7 && parts[3] == "scenarios" && parts[5] == "opendss" {
		region := parts[1]
		subregion := parts[2]
		feeder := parts[len(parts)-1]
		return path.Join(region, subregion, feeder), nil
	}
	return trimmed, nil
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
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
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
				Size:         obj.Size,
				HumanSize:    humanBytes(obj.Size),
				LastModified: obj.LastModified,
			})
		}

		if !parsed.IsTruncated || parsed.NextContinuationToken == "" {
			break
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
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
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
		_ = os.WriteFile(cacheFile, body, 0o644)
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

	id := fmt.Sprintf("dl-%d", c.jobSeq.Add(1))
	job := &DownloadJob{
		ID:        id,
		Prefix:    prefix,
		DestDir:   filepath.Join(c.feedersDir, filepath.FromSlash(localRelDir)),
		Status:    "running",
		StartedAt: time.Now().UTC(),
	}

	c.jobsMu.Lock()
	c.jobs[id] = job
	c.jobsMu.Unlock()

	go c.executeDownload(job, prefix, localRelDir)
	return c.cloneJob(job), nil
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

func (c *SmartDSClient) cloneJob(j *DownloadJob) *DownloadJob {
	c.jobsMu.RLock()
	defer c.jobsMu.RUnlock()
	cp := *j
	return &cp
}

type downloadItem struct {
	s3Key   string
	relDest string
	size    int64
}

func (c *SmartDSClient) executeDownload(job *DownloadJob, prefix, localRelDir string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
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
		if pErr == nil {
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
							})
							totalBytes += f.Size
						}
					}
				}
			}
		}
		parentPref = parentSmartDSPrefix(parentPref)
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
	for _, item := range items {
		targetPath, err := ValidateDownloadPath(c.feedersDir, item.s3Key, item.relDest)
		if err != nil {
			fail(err)
			return
		}
		written, err := c.downloadSingleObject(ctx, item.s3Key, targetPath)
		if err != nil {
			fail(err)
			return
		}
		if strings.EqualFold(filepath.Base(targetPath), "Master.dss") && masterDSSPath == "" {
			masterDSSPath = targetPath
		}
		c.jobsMu.Lock()
		job.FilesCompleted++
		job.BytesDownloaded += written
		c.jobsMu.Unlock()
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
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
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
		if !parsed.IsTruncated || parsed.NextContinuationToken == "" {
			break
		}
		token = parsed.NextContinuationToken
	}
	return all, nil
}

func (c *SmartDSClient) downloadSingleObject(ctx context.Context, s3Key, targetPath string) (int64, error) {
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
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("download %s: %w", s3Key, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("download %s returned HTTP %d", s3Key, resp.StatusCode)
	}

	tmpPath := targetPath + ".part"
	f, err := os.Create(tmpPath)
	if err != nil {
		return 0, err
	}
	written, copyErr := io.Copy(f, io.LimitReader(resp.Body, 256<<20))
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(tmpPath)
		return 0, copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		return 0, closeErr
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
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
