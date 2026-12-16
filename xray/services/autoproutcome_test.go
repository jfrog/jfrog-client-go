package services

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jfrog/jfrog-client-go/auth"
	"github.com/jfrog/jfrog-client-go/http/jfroghttpclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type autoPrOutcomeTestDetails struct {
	auth.CommonConfigFields
}

func (d *autoPrOutcomeTestDetails) GetVersion() (string, error) {
	return "", nil
}

func newTestAutoPrOutcomeService(t *testing.T, serverUrl string) *AutoPrOutcomeService {
	details := &autoPrOutcomeTestDetails{}
	details.SetUrl(serverUrl + "/")
	client, err := jfroghttpclient.JfrogClientBuilder().Build()
	require.NoError(t, err)
	service := NewAutoPrOutcomeService(client)
	service.XrayDetails = details
	return service
}

func TestAutoPrOutcome_SendsExpectedRequest(t *testing.T) {
	var got AutoPrOutcome
	var gotQuery string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/remediation_profiles/auto_pr/outcome", r.URL.Path)
		gotQuery = r.URL.RawQuery
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	service := newTestAutoPrOutcomeService(t, server.URL)
	service.ScopeProjectKey = "myproj"
	want := AutoPrOutcome{RepoUrl: "https://github.com/o/r", Branch: "main", ComponentName: "lodash", FixVersion: "4.17.21", Outcome: AutoPrOutcomePrCreated, PrUrl: "https://github.com/o/r/pull/3"}
	require.NoError(t, service.Report(want))
	assert.Equal(t, want, got)
	assert.Equal(t, "projectKey=myproj", gotQuery)
}

func TestAutoPrOutcome_ErrorStatuses(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusForbidden, http.StatusInternalServerError} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
		}))
		err := newTestAutoPrOutcomeService(t, server.URL).Report(AutoPrOutcome{Outcome: AutoPrOutcomeFailed})
		server.Close()
		assert.Error(t, err, "status %d", status)
	}
}
