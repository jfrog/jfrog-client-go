package services

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/jfrog/jfrog-client-go/auth"
	"github.com/jfrog/jfrog-client-go/http/jfroghttpclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParsePropSearchURI(t *testing.T) {
	tests := []struct {
		name   string
		uri    string
		want   SkillPropertySearchResult
		wantOK bool
	}{
		{
			name:   "valid URI",
			uri:    "https://example.jfrog.io/artifactory/api/storage/rafi-skills/4chan-reader/1.0.0/4chan-reader-1.0.0.zip",
			want:   SkillPropertySearchResult{Repo: "rafi-skills", Name: "4chan-reader", Version: "1.0.0", URI: "https://example.jfrog.io/artifactory/api/storage/rafi-skills/4chan-reader/1.0.0/4chan-reader-1.0.0.zip"},
			wantOK: true,
		},
		{
			name:   "valid URI with different version",
			uri:    "https://host.com/artifactory/api/storage/my-repo/my-skill/2.3.1/my-skill-2.3.1.zip",
			want:   SkillPropertySearchResult{Repo: "my-repo", Name: "my-skill", Version: "2.3.1", URI: "https://host.com/artifactory/api/storage/my-repo/my-skill/2.3.1/my-skill-2.3.1.zip"},
			wantOK: true,
		},
		{
			name:   "no api/storage segment",
			uri:    "https://host.com/artifactory/rafi-skills/4chan-reader/1.0.0/file.zip",
			want:   SkillPropertySearchResult{},
			wantOK: false,
		},
		{
			name:   "too few path segments",
			uri:    "https://host.com/artifactory/api/storage/repo/slug",
			want:   SkillPropertySearchResult{},
			wantOK: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parsePropSearchURI(tt.uri)
			assert.Equal(t, tt.wantOK, ok)
			if ok {
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

// testServiceDetails is a minimal auth.ServiceDetails good enough to point a service
// at an httptest.Server. It can't import artifactory/auth's real implementation here:
// that package imports this one (artifactory/services), which would be a cycle.
type testServiceDetails struct {
	auth.CommonConfigFields
}

func (d *testServiceDetails) GetVersion() (string, error) { return "", nil }

// newMockSkillsServer wires a SkillsService to an httptest.Server driven by handler.
// The returned server must be closed by the caller.
func newMockSkillsServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *SkillsService) {
	t.Helper()
	testServer := httptest.NewServer(handler)

	details := &testServiceDetails{}
	details.SetUrl(testServer.URL + "/")

	client, err := jfroghttpclient.JfrogClientBuilder().Build()
	require.NoError(t, err)

	svc := NewSkillsService(client)
	svc.ArtDetails = details
	return testServer, svc
}

// pagedVersionsHandler serves a fixed set of versions (newest first, matching real
// server order) with real limit/cursor pagination semantics: cursor is the version
// string to resume after, and nextCursor is omitted (not empty-stringed) once the
// last page has been served - mirroring the live behavior confirmed against
// agent-skills/readme-standard on bukgradlefix.jfrogdev.org.
func pagedVersionsHandler(t *testing.T, all []SkillVersion) (http.HandlerFunc, *[]*recordedRequest) {
	t.Helper()
	var requests []*recordedRequest
	return func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, &recordedRequest{RawQuery: r.URL.RawQuery})

		limit := 0
		if l := r.URL.Query().Get("limit"); l != "" {
			_, err := fmt.Sscanf(l, "%d", &limit)
			require.NoError(t, err)
		}
		cursor := r.URL.Query().Get("cursor")

		start := 0
		if cursor != "" {
			for i, v := range all {
				if v.Version == cursor {
					start = i + 1
					break
				}
			}
		}
		end := start + limit
		if limit <= 0 || end > len(all) {
			end = len(all)
		}
		page := all[start:end]

		resp := skillVersionsResponse{Items: page}
		if end < len(all) {
			resp.NextCursor = page[len(page)-1].Version
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		require.NoError(t, json.NewEncoder(w).Encode(resp))
	}, &requests
}

// recordedRequest captures just what these tests assert on.
type recordedRequest struct {
	RawQuery string
}

func TestSkillsService_ListVersions_DefaultsLimitWhenNonPositive(t *testing.T) {
	all := []SkillVersion{{Version: "1.0.1", CreatedAt: 1}}
	handler, requests := pagedVersionsHandler(t, all)
	server, svc := newMockSkillsServer(t, handler)
	defer server.Close()

	versions, nextCursor, err := svc.ListVersions("repo", "my-skill", 0, "")
	require.NoError(t, err)
	assert.Equal(t, all, versions)
	assert.Empty(t, nextCursor)
	require.Len(t, *requests, 1)
	assert.Contains(t, (*requests)[0].RawQuery, fmt.Sprintf("limit=%d", DefaultSkillVersionsLimit))
}

func TestSkillsService_ListVersions_TruncatesAndReturnsCursor(t *testing.T) {
	all := []SkillVersion{
		{Version: "1.0.3", CreatedAt: 3},
		{Version: "1.0.2", CreatedAt: 2},
		{Version: "1.0.1", CreatedAt: 1},
	}
	handler, _ := pagedVersionsHandler(t, all)
	server, svc := newMockSkillsServer(t, handler)
	defer server.Close()

	versions, nextCursor, err := svc.ListVersions("repo", "my-skill", 2, "")
	require.NoError(t, err)
	assert.Equal(t, all[:2], versions)
	assert.Equal(t, "1.0.2", nextCursor)
}

func TestSkillsService_ListVersions_CursorResumesAfterLastItem(t *testing.T) {
	all := []SkillVersion{
		{Version: "1.0.3", CreatedAt: 3},
		{Version: "1.0.2", CreatedAt: 2},
		{Version: "1.0.1", CreatedAt: 1},
	}
	handler, _ := pagedVersionsHandler(t, all)
	server, svc := newMockSkillsServer(t, handler)
	defer server.Close()

	versions, nextCursor, err := svc.ListVersions("repo", "my-skill", 2, "1.0.2")
	require.NoError(t, err)
	assert.Equal(t, all[2:], versions)
	assert.Empty(t, nextCursor)
}

func TestSkillsService_ListVersions_PaginatesUntilExhausted(t *testing.T) {
	// Simulates a skill with more versions than a single page: the caller must loop
	// on nextCursor to see all of them, and the loop must terminate (no infinite spin).
	all := make([]SkillVersion, 5)
	for i := range all {
		all[i] = SkillVersion{Version: fmt.Sprintf("1.0.%d", len(all)-i), CreatedAt: int64(len(all) - i)}
	}
	handler, requests := pagedVersionsHandler(t, all)
	server, svc := newMockSkillsServer(t, handler)
	defer server.Close()

	var collected []SkillVersion
	cursor := ""
	for i := 0; i < len(all)+1; i++ { // hard cap so a broken loop fails the test instead of hanging
		page, next, err := svc.ListVersions("repo", "my-skill", 2, cursor)
		require.NoError(t, err)
		collected = append(collected, page...)
		if next == "" {
			break
		}
		cursor = next
	}
	assert.Equal(t, all, collected)
	assert.Equal(t, 3, len(*requests)) // 2 + 2 + 1, minimum calls for 5 items at page size 2
}

func TestSkillsService_ListVersions_NotFound(t *testing.T) {
	server, svc := newMockSkillsServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	defer server.Close()

	versions, nextCursor, err := svc.ListVersions("repo", "missing-skill", DefaultSkillVersionsLimit, "")
	require.Error(t, err)
	assert.Nil(t, versions)
	assert.Empty(t, nextCursor)
}

// versionDetailHandler serves the single-version detail endpoint
// (skills/{slug}/versions/{version}): 200 with the version body when it's in `all`,
// 404 otherwise - matching live behavior confirmed against
// agent-skills/readme-standard on bukgradlefix.jfrogdev.org.
func versionDetailHandler(t *testing.T, all []SkillVersion) (http.HandlerFunc, *[]*recordedRequest) {
	t.Helper()
	var requests []*recordedRequest
	return func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, &recordedRequest{RawQuery: r.URL.RawQuery})

		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		requested := parts[len(parts)-1]
		for _, v := range all {
			if v.Version == requested {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				require.NoError(t, json.NewEncoder(w).Encode(v))
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"errors": []map[string]any{{"status": http.StatusNotFound, "message": "Not found"}},
		}))
	}, &requests
}

func TestSkillsService_VersionExists(t *testing.T) {
	all := []SkillVersion{{Version: "1.0.2"}, {Version: "1.0.1"}}
	handler, requests := versionDetailHandler(t, all)
	server, svc := newMockSkillsServer(t, handler)
	defer server.Close()

	exists, err := svc.VersionExists("repo", "my-skill", "1.0.1")
	require.NoError(t, err)
	assert.True(t, exists)

	exists, err = svc.VersionExists("repo", "my-skill", "9.9.9")
	require.NoError(t, err)
	assert.False(t, exists)

	// A single targeted request per check - no pagination/listing involved.
	assert.Len(t, *requests, 2)
}

func TestSkillsService_VersionExists_ServerError(t *testing.T) {
	server, svc := newMockSkillsServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	defer server.Close()

	exists, err := svc.VersionExists("repo", "my-skill", "1.0.1")
	require.Error(t, err)
	assert.False(t, exists)
}

func TestSkillsService_VersionExists_EscapesSlugAndVersionInRequestPath(t *testing.T) {
	var capturedRequestURI string
	server, svc := newMockSkillsServer(t, func(w http.ResponseWriter, r *http.Request) {
		capturedRequestURI = r.RequestURI
		w.WriteHeader(http.StatusNotFound)
	})
	defer server.Close()

	_, err := svc.VersionExists("repo", "weird/slug name", "weird/version")
	require.NoError(t, err)
	assert.Contains(t, capturedRequestURI, url.PathEscape("weird/slug name"))
	assert.Contains(t, capturedRequestURI, url.PathEscape("weird/version"))
}

func TestSkillsService_SkillExists(t *testing.T) {
	var requests int
	server, svc := newMockSkillsServer(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		if strings.HasSuffix(r.URL.Path, "/my-skill") {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	defer server.Close()

	exists, err := svc.SkillExists("repo", "my-skill")
	require.NoError(t, err)
	assert.True(t, exists)

	exists, err = svc.SkillExists("repo", "missing-skill")
	require.NoError(t, err)
	assert.False(t, exists)

	// A single targeted request per check.
	assert.Equal(t, 2, requests)
}

func TestSkillsService_SkillExists_ServerError(t *testing.T) {
	server, svc := newMockSkillsServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	defer server.Close()

	exists, err := svc.SkillExists("repo", "my-skill")
	require.Error(t, err)
	assert.False(t, exists)
}

func TestSkillsService_SkillExists_EscapesSlugInRequestPath(t *testing.T) {
	var capturedRequestURI string
	server, svc := newMockSkillsServer(t, func(w http.ResponseWriter, r *http.Request) {
		capturedRequestURI = r.RequestURI
		w.WriteHeader(http.StatusNotFound)
	})
	defer server.Close()

	_, err := svc.SkillExists("repo", "weird/slug name")
	require.NoError(t, err)
	assert.Contains(t, capturedRequestURI, url.PathEscape("weird/slug name"))
}

func TestSkillsService_ListVersions_EscapesSlugInRequestPath(t *testing.T) {
	// r.URL.Path is decoded by net/http before the handler sees it, so the raw wire
	// form (r.RequestURI) is what actually proves the slug was escaped on the way out.
	var capturedRequestURI string
	server, svc := newMockSkillsServer(t, func(w http.ResponseWriter, r *http.Request) {
		capturedRequestURI = r.RequestURI
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		require.NoError(t, json.NewEncoder(w).Encode(skillVersionsResponse{}))
	})
	defer server.Close()

	_, _, err := svc.ListVersions("repo", "weird/slug name", 1, "")
	require.NoError(t, err)
	assert.Contains(t, capturedRequestURI, url.PathEscape("weird/slug name"))
	assert.NotContains(t, capturedRequestURI, "skills/weird/slug name/versions", "an unescaped slash would target a different path entirely")
}

func TestSkillsService_SearchSkillsPage_ParsesGitHubFieldsAndTotal(t *testing.T) {
	var gotQuery string
	server, svc := newMockSkillsServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"results":[{"name":"fd","version":"v1","source":"a/b","downloadUrl":"api/v1/download?x"}],"total":5}`))
	})
	defer server.Close()

	page, err := svc.SearchSkillsPage("repo", "fd", 1, 2)
	require.NoError(t, err)
	assert.Equal(t, 5, page.Total)
	assert.True(t, page.TotalKnown)
	require.Len(t, page.Results, 1)
	assert.Equal(t, "a/b", page.Results[0].Source)
	assert.Equal(t, "api/v1/download?x", page.Results[0].DownloadURL)
	assert.Contains(t, gotQuery, "offset=2")
	assert.Contains(t, gotQuery, "limit=1")
}

func TestSkillsService_SearchSkillsPage_OmitsZeroOffset(t *testing.T) {
	var gotQuery string
	server, svc := newMockSkillsServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"results":[]}`))
	})
	defer server.Close()
	_, err := svc.SearchSkills("repo", "q", 10)
	require.NoError(t, err)
	assert.NotContains(t, gotQuery, "offset")
}

func TestSkillsService_DownloadFromSource_Success(t *testing.T) {
	const commit = "0123456789abcdef0123456789abcdef01234567"
	var gotQuery url.Values
	server, svc := newMockSkillsServer(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/skills/repo/api/v1/download", r.URL.Path)
		gotQuery = r.URL.Query()
		w.Header().Set("X-JFrog-Skill-Version", commit)
		w.Header().Set("X-JFrog-Skill-Label", " v1 ")
		_, _ = w.Write([]byte("zip-bytes"))
	})
	defer server.Close()

	res, err := svc.DownloadFromSource("repo", SkillSourceDownloadParams{Source: "o/r", Skill: "s", Tag: "v1"})
	require.NoError(t, err)
	assert.Equal(t, []byte("zip-bytes"), res.Content)
	assert.Equal(t, commit, res.Commit)
	assert.Equal(t, "v1", res.Label, "the label is trimmed")
	assert.Equal(t, "o/r", gotQuery.Get("source"))
	assert.Equal(t, "s", gotQuery.Get("skill"))
	assert.Equal(t, "v1", gotQuery.Get("tag"))
	assert.Empty(t, gotQuery.Get("commit"))
}

func TestSkillsService_DownloadFromSource_ReturnsStatusWithoutRetry(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusForbidden, http.StatusNotFound, http.StatusNotImplemented, http.StatusBadGateway} {
		calls := 0
		server, svc := newMockSkillsServer(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"errors":[{"message":"m"}]}`))
		})
		_, err := svc.DownloadFromSource("repo", SkillSourceDownloadParams{Source: "o/r", Skill: "s"})
		server.Close()
		var dlErr *SkillDownloadError
		require.ErrorAs(t, err, &dlErr, "status %d", status)
		assert.Equal(t, status, dlErr.StatusCode)
		assert.Contains(t, string(dlErr.Body), "\"m\"")
		assert.Equal(t, 1, calls, "status %d must not be retried", status)
	}
}

func TestSkillsService_DownloadFromSource_LabelHeaderAbsent(t *testing.T) {
	const commit = "0123456789abcdef0123456789abcdef01234567"
	server, svc := newMockSkillsServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-JFrog-Skill-Version", commit)
		_, _ = w.Write([]byte("zip-bytes"))
	})
	defer server.Close()

	res, err := svc.DownloadFromSource("repo", SkillSourceDownloadParams{Source: "o/r", Skill: "s", Commit: commit})
	require.NoError(t, err)
	assert.Equal(t, commit, res.Commit)
	assert.Empty(t, res.Label, "the label can be absent: the caller falls back to the commit")
}

func TestSkillsService_DownloadFromSource_SendsCommitNotTag(t *testing.T) {
	const commit = "0123456789abcdef0123456789abcdef01234567"
	var gotQuery url.Values
	server, svc := newMockSkillsServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		_, _ = w.Write([]byte("zip-bytes"))
	})
	defer server.Close()

	_, err := svc.DownloadFromSource("repo", SkillSourceDownloadParams{Source: "o/r", Skill: "s", Commit: commit})
	require.NoError(t, err)
	assert.Equal(t, commit, gotQuery.Get("commit"))
	assert.Empty(t, gotQuery.Get("tag"))
}

func TestSkillsService_ListSkills_ReadsGitHubFields(t *testing.T) {
	const commitTop = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const commitNested = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	server, svc := newMockSkillsServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"items":[
			{"slug":"top","source":"o/r","downloadUrl":"u1","commit":"` + commitTop + `","latestVersion":{"version":"v1"}},
			{"slug":"nested","source":"o/r","latestVersion":{"version":"v2","commit":"` + commitNested + `"}},
			{"slug":"local","latestVersion":{"version":"1.0.0"}}]}`))
	})
	defer server.Close()

	items, nextCursor, err := svc.ListSkills("repo", 10, "", "")
	require.NoError(t, err)
	assert.Empty(t, nextCursor)
	require.Len(t, items, 3)
	assert.Equal(t, "o/r", items[0].Source)
	assert.Equal(t, "u1", items[0].DownloadURL)
	assert.Equal(t, commitTop, items[0].Commit)
	assert.Empty(t, items[1].Commit, "a nested commit stays in LatestVersion")
	assert.Equal(t, commitNested, items[1].LatestVersion.Commit)
	assert.Empty(t, items[2].Source)
	assert.Empty(t, items[2].Commit)
}

func TestSkillsService_SearchSkillsPage_ReadsCommit(t *testing.T) {
	const commit = "cccccccccccccccccccccccccccccccccccccccc"
	server, svc := newMockSkillsServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"name":"s","version":"v1.0.0","commit":"` + commit + `","source":"o/r"}],"total":1}`))
	})
	defer server.Close()

	page, err := svc.SearchSkillsPage("repo", "s", 10, 0)
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	assert.Equal(t, commit, page.Results[0].Commit)
	assert.Equal(t, "v1.0.0", page.Results[0].Version)
}

func TestSkillsService_ListVersions_ReadsCommit(t *testing.T) {
	const commit = "dddddddddddddddddddddddddddddddddddddddd"
	server, svc := newMockSkillsServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"items":[{"version":"0.0.0-20261204153020-dddddddddddd","commit":"` + commit + `"}]}`))
	})
	defer server.Close()

	versions, _, err := svc.ListVersions("repo", "s", 10, "")
	require.NoError(t, err)
	require.Len(t, versions, 1)
	assert.Equal(t, commit, versions[0].Commit)
}

func TestSkillsService_DownloadFromSource_CommitHeaderAbsent(t *testing.T) {
	server, svc := newMockSkillsServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("zip-bytes"))
	})
	defer server.Close()

	res, err := svc.DownloadFromSource("repo", SkillSourceDownloadParams{Source: "o/r", Skill: "s"})
	require.NoError(t, err)
	assert.Empty(t, res.Commit, "the caller must handle a missing commit header")
	assert.Equal(t, []byte("zip-bytes"), res.Content)
}

func TestSkillsService_DownloadFromSource_EscapesQueryValues(t *testing.T) {
	var gotQuery url.Values
	var gotPath string
	server, svc := newMockSkillsServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		gotPath = r.URL.EscapedPath()
		_, _ = w.Write([]byte("zip-bytes"))
	})
	defer server.Close()

	_, err := svc.DownloadFromSource("my repo", SkillSourceDownloadParams{Source: "o/r&x=1", Skill: "a b#c", Tag: "v 1/2"})
	require.NoError(t, err)
	assert.Equal(t, "/api/skills/my%20repo/api/v1/download", gotPath)
	assert.Equal(t, "o/r&x=1", gotQuery.Get("source"))
	assert.Equal(t, "a b#c", gotQuery.Get("skill"))
	assert.Equal(t, "v 1/2", gotQuery.Get("tag"))
	assert.Empty(t, gotQuery.Get("x"), "a value must not add a new parameter")
}

func TestSkillDownloadError_ErrorAndErrorsAs(t *testing.T) {
	err := fmt.Errorf("wrapped: %w", &SkillDownloadError{StatusCode: http.StatusForbidden, Body: []byte(" no permission \n")})
	var downloadErr *SkillDownloadError
	require.ErrorAs(t, err, &downloadErr)
	assert.Equal(t, http.StatusForbidden, downloadErr.StatusCode)
	assert.Equal(t, "skill download failed with status 403: no permission", downloadErr.Error())
}

func TestSkillsService_SearchSkillsPage_OffsetAndTotal(t *testing.T) {
	var gotQuery url.Values
	server, svc := newMockSkillsServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		_, _ = w.Write([]byte(`{"results":[{"name":"a"},{"name":"b"}]}`))
	})
	defer server.Close()

	page, err := svc.SearchSkillsPage("repo", "a b", 10, 30)
	require.NoError(t, err)
	assert.Equal(t, "a b", gotQuery.Get("q"))
	assert.Equal(t, "10", gotQuery.Get("limit"))
	assert.Equal(t, "30", gotQuery.Get("offset"))
	assert.Zero(t, page.Total, "without a total in the response, Total stays 0")
	assert.False(t, page.TotalKnown, "the missing total is visible to the caller")
	assert.Len(t, page.Results, 2)
}

// A real total of 0 is not the same as a missing total.
func TestSkillsService_SearchSkillsPage_ZeroTotalIsKnown(t *testing.T) {
	server, svc := newMockSkillsServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"results":[],"total":0}`))
	})
	defer server.Close()

	page, err := svc.SearchSkillsPage("repo", "a", 10, 0)
	require.NoError(t, err)
	assert.Zero(t, page.Total)
	assert.True(t, page.TotalKnown)
}

func TestSkillsService_SearchSkillsPage_DefaultsLimitAndClampsOffset(t *testing.T) {
	var gotQuery url.Values
	server, svc := newMockSkillsServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		_, _ = w.Write([]byte(`{"results":[],"total":0}`))
	})
	defer server.Close()

	_, err := svc.SearchSkillsPage("repo", "a", 0, -5)
	require.NoError(t, err)
	assert.Equal(t, fmt.Sprintf("%d", DefaultSkillSearchLimit), gotQuery.Get("limit"))
	assert.False(t, gotQuery.Has("offset"), "a negative offset is sent as no offset")
}

func TestSkillListItem_LatestCommit(t *testing.T) {
	tests := []struct {
		name string
		item SkillListItem
		want string
	}{
		{name: "top level", item: SkillListItem{Commit: "aaa"}, want: "aaa"},
		{name: "latest version", item: SkillListItem{LatestVersion: &SkillVersion{Commit: "bbb"}}, want: "bbb"},
		{name: "top level wins", item: SkillListItem{Commit: "aaa", LatestVersion: &SkillVersion{Commit: "bbb"}}, want: "aaa"},
		{name: "none", item: SkillListItem{}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.item.LatestCommit())
		})
	}
}
