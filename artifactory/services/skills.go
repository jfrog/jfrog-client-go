package services

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/jfrog/jfrog-client-go/auth"
	"github.com/jfrog/jfrog-client-go/http/jfroghttpclient"
	"github.com/jfrog/jfrog-client-go/utils"
	"github.com/jfrog/jfrog-client-go/utils/errorutils"
	"github.com/jfrog/jfrog-client-go/utils/log"
)

// Xray gate status values returned by the Skills xrayStatus endpoint.
const (
	SkillXrayStatusNotInEntitlement = "NOT_IN_ENTITLEMENT"
	SkillXrayStatusDisabledForRepo  = "XRAY_DISABLED_FOR_REPO"
	SkillXrayStatusScanInProgress   = "SCAN_IN_PROGRESS"
	SkillXrayStatusBlocked          = "BLOCKED"
	SkillXrayStatusApproved         = "APPROVED"

	SkillSortByUpdated   = "updated"
	SkillSortByDownloads = "downloads"

	// DefaultSkillVersionsLimit is the per-call page size ListVersions falls back to
	// when the caller doesn't specify one (limit <= 0). Callers that want a different
	// page size - e.g. jfrog-cli-artifactory - should pass their own limit explicitly
	// rather than relying on this value.
	DefaultSkillVersionsLimit = 200
	// DefaultSkillSearchLimit is the page size SearchSkillsPage falls back to when limit <= 0.
	// It is the server default for the search endpoint (the server accepts 1 to 100).
	DefaultSkillSearchLimit = 20
)

// SkillXrayStatusResponse is the response from the Skills Xray gate status endpoint.
type SkillXrayStatusResponse struct {
	Status  string `json:"status"`
	RepoKey string `json:"repoKey"`
	Path    string `json:"path"`
}

type SkillsService struct {
	client     *jfroghttpclient.JfrogHttpClient
	ArtDetails auth.ServiceDetails
}

func NewSkillsService(client *jfroghttpclient.JfrogHttpClient) *SkillsService {
	return &SkillsService{client: client}
}

func (ss *SkillsService) GetJfrogHttpClient() *jfroghttpclient.JfrogHttpClient {
	return ss.client
}

// ListVersions lists the versions published for repoKey/slug.
// limit <= 0 falls back to DefaultSkillVersionsLimit; cursor resumes from previous page ("" starts from beginning).
func (ss *SkillsService) ListVersions(repoKey, slug string, limit int, cursor string) ([]SkillVersion, string, error) {
	log.Debug(fmt.Sprintf("Listing versions for skill '%s' in repo '%s'...", slug, repoKey))
	if limit <= 0 {
		limit = DefaultSkillVersionsLimit
	}
	endpoint := fmt.Sprintf("skills/%s/versions?limit=%d&cursor=%s", url.PathEscape(slug), limit, url.QueryEscape(cursor))
	body, err := ss.sendGet(repoKey, endpoint)
	if err != nil {
		return nil, "", err
	}

	var wrapper skillVersionsResponse
	if err = json.Unmarshal(body, &wrapper); err != nil {
		return nil, "", errorutils.CheckErrorf("failed to parse skill versions response: %s", err.Error())
	}
	return wrapper.Items, wrapper.NextCursor, nil
}

func (ss *SkillsService) ListSkills(repoKey string, limit int, cursor, sortBy string) ([]SkillListItem, string, error) {
	log.Debug(fmt.Sprintf("Listing skills in repo '%s'...", repoKey))
	sort := SkillSortByUpdated
	if sortBy == SkillSortByDownloads {
		sort = sortBy
	}
	endpoint := fmt.Sprintf("skills?limit=%d&cursor=%s&sort=%s", limit, url.QueryEscape(cursor), sort)
	body, err := ss.sendGet(repoKey, endpoint)
	if err != nil {
		return nil, "", err
	}

	var wrapper skillListResponse
	if err = json.Unmarshal(body, &wrapper); err != nil {
		return nil, "", errorutils.CheckErrorf("failed to parse skill list response: %s", err.Error())
	}
	return wrapper.Items, wrapper.NextCursor, nil
}

// SearchSkills returns the first page of results (offset 0). Use SearchSkillsPage to read the next pages.
func (ss *SkillsService) SearchSkills(repoKey, query string, limit int) ([]SkillSearchResult, error) {
	page, err := ss.SearchSkillsPage(repoKey, query, limit, 0)
	if err != nil {
		return nil, err
	}
	return page.Results, nil
}

// SearchSkillsPage searches repoKey and returns one page starting at offset, with the total number of matches.
// limit <= 0 falls back to DefaultSkillSearchLimit, and a negative offset is treated as 0.
func (ss *SkillsService) SearchSkillsPage(repoKey, query string, limit, offset int) (*SkillSearchPage, error) {
	if limit <= 0 {
		limit = DefaultSkillSearchLimit
	}
	if offset < 0 {
		offset = 0
	}
	log.Debug(fmt.Sprintf("Searching skills in repo '%s' with query '%s' (offset %d)...", repoKey, query, offset))
	endpoint := fmt.Sprintf("search?q=%s&limit=%d", url.QueryEscape(query), limit)
	if offset > 0 {
		endpoint += fmt.Sprintf("&offset=%d", offset)
	}
	body, err := ss.sendGet(repoKey, endpoint)
	if err != nil {
		return nil, err
	}

	var wrapper skillSearchResponse
	if err = json.Unmarshal(body, &wrapper); err != nil {
		return nil, errorutils.CheckErrorf("failed to parse skill search response: %s", err.Error())
	}
	page := &SkillSearchPage{Results: wrapper.Results}
	if wrapper.Total != nil {
		page.Total = *wrapper.Total
		page.TotalKnown = true
	}
	return page, nil
}

// DownloadFromSource downloads one skill of a GitHub repository (api/v1/download?source=&skill=).
// Source and Skill are required, and Tag and Commit cannot be set together. This method does not check
// these rules: the server answers 400 when they are broken, and the caller should check them first.
// A status other than 200 is returned as *SkillDownloadError so the caller can tell a scan in progress,
// a policy block and a missing skill apart. Status-based retries are disabled for this call: 429 and 5xx carry
// meaning here and must reach the caller instead of becoming a generic "executor timeout" error.
// Connection errors are still retried by the HTTP client.
func (ss *SkillsService) DownloadFromSource(repoKey string, params SkillSourceDownloadParams) (*SkillSourceDownload, error) {
	values := url.Values{}
	values.Set("source", params.Source)
	values.Set("skill", params.Skill)
	if params.Tag != "" {
		values.Set("tag", params.Tag)
	}
	if params.Commit != "" {
		values.Set("commit", params.Commit)
	}
	baseURL := utils.AddTrailingSlashIfNeeded(ss.ArtDetails.GetUrl())
	requestURL := fmt.Sprintf("%sapi/skills/%s/api/v1/download?%s", baseURL, url.PathEscape(repoKey), values.Encode())
	log.Debug("Skills API request:", requestURL)

	httpDetails := ss.ArtDetails.CreateHttpClientDetails()
	httpDetails.PreRetryInterceptors = append(httpDetails.PreRetryInterceptors, func() bool { return false })
	resp, body, _, err := ss.client.SendGet(requestURL, true, &httpDetails)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &SkillDownloadError{StatusCode: resp.StatusCode, Body: body}
	}
	commit := strings.TrimSpace(resp.Header.Get("X-JFrog-Skill-Version"))
	label := strings.TrimSpace(resp.Header.Get("X-JFrog-Skill-Label"))
	return &SkillSourceDownload{Content: body, Commit: commit, Label: label}, nil
}

// VersionExists reports whether version is published for repoKey/slug.
// It hits the version-detail endpoint directly (a single request, 200 or 404)
// rather than listing versions and paginating through them.
func (ss *SkillsService) VersionExists(repoKey, slug, version string) (bool, error) {
	log.Debug(fmt.Sprintf("Checking whether version '%s' exists for skill '%s' in repo '%s'...", version, slug, repoKey))
	baseURL := utils.AddTrailingSlashIfNeeded(ss.ArtDetails.GetUrl())
	requestURL := fmt.Sprintf("%sapi/skills/%s/api/v1/skills/%s/versions/%s", baseURL, url.PathEscape(repoKey), url.PathEscape(slug), url.PathEscape(version))
	log.Debug("Skills API request:", requestURL)

	httpDetails := ss.ArtDetails.CreateHttpClientDetails()
	resp, body, _, err := ss.client.SendGet(requestURL, true, &httpDetails)
	if err != nil {
		return false, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if err = errorutils.CheckResponseStatusWithBody(resp, body, http.StatusOK); err != nil {
		return false, err
	}
	return true, nil
}

// SkillExists reports whether slug is published in repoKey.
// It hits the skill-metadata endpoint directly (a single request, 200 or 404)
// rather than listing versions to infer existence.
func (ss *SkillsService) SkillExists(repoKey, slug string) (bool, error) {
	log.Debug(fmt.Sprintf("Checking whether skill '%s' exists in repo '%s'...", slug, repoKey))
	baseURL := utils.AddTrailingSlashIfNeeded(ss.ArtDetails.GetUrl())
	requestURL := fmt.Sprintf("%sapi/skills/%s/api/v1/skills/%s", baseURL, url.PathEscape(repoKey), url.PathEscape(slug))
	log.Debug("Skills API request:", requestURL)

	httpDetails := ss.ArtDetails.CreateHttpClientDetails()
	resp, body, _, err := ss.client.SendGet(requestURL, true, &httpDetails)
	if err != nil {
		return false, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if err = errorutils.CheckResponseStatusWithBody(resp, body, http.StatusOK); err != nil {
		return false, err
	}
	return true, nil
}

// SearchByProperty uses the Artifactory property search API to find skills
// by their skill.name property across all repositories.
func (ss *SkillsService) SearchByProperty(query string) ([]SkillPropertySearchResult, error) {
	log.Debug(fmt.Sprintf("Searching skills by property skill.name='%s'...", query))
	baseURL := utils.AddTrailingSlashIfNeeded(ss.ArtDetails.GetUrl())
	searchURL := fmt.Sprintf("%sapi/search/prop?skill.name=%s", baseURL, query)
	log.Debug("Property search request:", searchURL)

	httpDetails := ss.ArtDetails.CreateHttpClientDetails()
	resp, body, _, err := ss.client.SendGet(searchURL, true, &httpDetails)
	if err != nil {
		return nil, err
	}
	if err = errorutils.CheckResponseStatusWithBody(resp, body, http.StatusOK); err != nil {
		return nil, err
	}

	var wrapper propSearchResponse
	if err = json.Unmarshal(body, &wrapper); err != nil {
		return nil, errorutils.CheckErrorf("failed to parse property search response: %s", err.Error())
	}

	var results []SkillPropertySearchResult
	for _, item := range wrapper.Results {
		r, ok := parsePropSearchURI(item.URI)
		if !ok {
			log.Warn(fmt.Sprintf("Skipping property search result with unparseable URI: %s", item.URI))
			continue
		}
		results = append(results, r)
	}
	return results, nil
}

// parsePropSearchURI extracts repo, slug, and version from a URI like:
// https://host/artifactory/api/storage/{repo}/{slug}/{version}/{slug}-{version}.zip
func parsePropSearchURI(uri string) (SkillPropertySearchResult, bool) {
	idx := strings.Index(uri, "/api/storage/")
	if idx == -1 {
		return SkillPropertySearchResult{}, false
	}
	// path after /api/storage/ => {repo}/{slug}/{version}/{file}
	path := uri[idx+len("/api/storage/"):]
	parts := strings.SplitN(path, "/", 4)
	if len(parts) < 3 {
		return SkillPropertySearchResult{}, false
	}
	return SkillPropertySearchResult{
		Repo:    parts[0],
		Name:    parts[1],
		Version: parts[2],
		URI:     uri,
	}, true
}

// GetXrayStatus calls the Skills Xray gate endpoint to check the scan status of a skill artifact.
// This endpoint uses api/skills/{repoKey}/xrayStatus (no /api/v1/ segment).
func (ss *SkillsService) GetXrayStatus(repoKey, artifactPath string) (*SkillXrayStatusResponse, error) {
	baseURL := utils.AddTrailingSlashIfNeeded(ss.ArtDetails.GetUrl())
	requestURL := fmt.Sprintf("%sapi/skills/%s/xrayStatus?path=%s", baseURL, url.PathEscape(repoKey), url.QueryEscape(artifactPath))
	log.Debug("Skills Xray status request:", requestURL)

	httpDetails := ss.ArtDetails.CreateHttpClientDetails()
	resp, body, _, err := ss.client.SendGet(requestURL, true, &httpDetails)
	if err != nil {
		return nil, err
	}
	if err = errorutils.CheckResponseStatusWithBody(resp, body, http.StatusOK); err != nil {
		return nil, err
	}

	var result SkillXrayStatusResponse
	if err = json.Unmarshal(body, &result); err != nil {
		return nil, errorutils.CheckErrorf("failed to parse xray status response: %s", err.Error())
	}
	return &result, nil
}

func (ss *SkillsService) sendGet(repoKey, endpoint string) ([]byte, error) {
	baseURL := utils.AddTrailingSlashIfNeeded(ss.ArtDetails.GetUrl())
	requestURL := fmt.Sprintf("%sapi/skills/%s/api/v1/%s", baseURL, url.PathEscape(repoKey), endpoint)
	log.Debug("Skills API request:", requestURL)

	httpDetails := ss.ArtDetails.CreateHttpClientDetails()
	resp, body, _, err := ss.client.SendGet(requestURL, true, &httpDetails)
	if err != nil {
		return nil, err
	}
	if err = errorutils.CheckResponseStatusWithBody(resp, body, http.StatusOK); err != nil {
		return nil, err
	}
	log.Debug("Artifactory response:", resp.Status)
	return body, nil
}

// SkillVersion describes one published version of a skill.
type SkillVersion struct {
	Version string `json:"version"`
	// Commit is the full 40-character commit id (GitHub skills only). Version is then the label.
	Commit    string `json:"commit,omitempty"`
	CreatedAt int64  `json:"createdAt,omitempty"`
	Changelog string `json:"changelog,omitempty"`
}

type SkillSearchResult struct {
	Name string `json:"name"`
	// Version is the label for a GitHub skill (the Git tag, or 0.0.0-<time>-<sha12>).
	Version string `json:"version,omitempty"`
	// Commit is the full 40-character commit id (GitHub skills only).
	Commit      string `json:"commit,omitempty"`
	Description string `json:"description,omitempty"`
	// Source is the GitHub owner/repo of a skill downloaded through a GitHub remote; empty for local skills.
	Source string `json:"source,omitempty"`
	// DownloadURL is relative to the repository base URL and pins the commit (GitHub skills only).
	DownloadURL string `json:"downloadUrl,omitempty"`
}

// SkillSearchPage is one page of search results with the total number of matches.
// TotalKnown is false when the server sent no total. Total is then 0, and a caller that pages through
// results must stop when a page is empty or shorter than the limit.
type SkillSearchPage struct {
	Results    []SkillSearchResult
	Total      int
	TotalKnown bool
}

// SkillSourceDownloadParams selects one skill of a GitHub repository served by a Skills remote repository,
// or by a virtual repository with a GitHub remote member. Tag and Commit are mutually exclusive;
// with neither, the newest commit of the default branch is served.
type SkillSourceDownloadParams struct {
	Source string // owner/repo
	Skill  string
	Tag    string
	Commit string // full 40-character commit id
}

// SkillSourceDownload is a downloaded GitHub skill zip.
type SkillSourceDownload struct {
	Content []byte
	// Commit is the 40-character commit id the zip was cut from (X-JFrog-Skill-Version header).
	// It is empty when the server did not send the header. Validate it before you use it in a file path.
	Commit string
	// Label is the version label (X-JFrog-Skill-Label header). It can be empty: use the commit then.
	// Validate it before you use it in a file path.
	Label string
}

// SkillDownloadError is returned when the download endpoint answers with a status other than 200.
type SkillDownloadError struct {
	StatusCode int
	Body       []byte
}

func (e *SkillDownloadError) Error() string {
	return fmt.Sprintf("skill download failed with status %d: %s", e.StatusCode, strings.TrimSpace(string(e.Body)))
}

type SkillPropertySearchResult struct {
	Repo    string `json:"repo"`
	Name    string `json:"name"`
	Version string `json:"version"`
	URI     string `json:"uri"`
}

type SkillListItem struct {
	Slug        string `json:"slug"`
	DisplayName string `json:"displayName,omitempty"`
	Summary     string `json:"summary,omitempty"`
	// Source and DownloadURL are set for GitHub skills only (see SkillSearchResult).
	Source      string `json:"source,omitempty"`
	DownloadURL string `json:"downloadUrl,omitempty"`
	// Commit is the full 40-character commit id (GitHub skills only). The contract puts it in
	// LatestVersion.Commit; some servers send it at the top level of the item, so both are read.
	Commit        string        `json:"commit,omitempty"`
	LatestVersion *SkillVersion `json:"latestVersion,omitempty"`
	Versions      int           `json:"versions,omitempty"`
	Updated       string        `json:"updated,omitempty"`
}

// LatestCommit returns the full commit id of the latest version of a GitHub skill. The contract puts it in
// LatestVersion.Commit, and some servers send it at the top level of the item: this reads both.
func (item SkillListItem) LatestCommit() string {
	if item.Commit != "" {
		return item.Commit
	}
	if item.LatestVersion != nil {
		return item.LatestVersion.Commit
	}
	return ""
}

type skillListResponse struct {
	Items      []SkillListItem `json:"items"`
	NextCursor string          `json:"nextCursor,omitempty"`
	Total      int             `json:"total,omitempty"`
}

type skillVersionsResponse struct {
	Items      []SkillVersion `json:"items"`
	NextCursor string         `json:"nextCursor,omitempty"`
}

type skillSearchResponse struct {
	Results []SkillSearchResult `json:"results"`
	Total   *int                `json:"total,omitempty"`
	Offset  int                 `json:"offset,omitempty"`
	Limit   int                 `json:"limit,omitempty"`
}

type propSearchResponse struct {
	Results []propSearchResultItem `json:"results"`
}

type propSearchResultItem struct {
	URI string `json:"uri"`
}
