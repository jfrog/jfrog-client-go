package services

import (
	"encoding/json"
	"net/http"

	"github.com/jfrog/jfrog-client-go/auth"
	"github.com/jfrog/jfrog-client-go/http/jfroghttpclient"
	"github.com/jfrog/jfrog-client-go/utils"
	"github.com/jfrog/jfrog-client-go/utils/errorutils"
	xscutils "github.com/jfrog/jfrog-client-go/xsc/services/utils"
)

const autoPrOutcomeApiSuffix = "auto_pr/outcome"

type AutoPrOutcomeType string

const (
	AutoPrOutcomePrCreated AutoPrOutcomeType = "pr_created"
	AutoPrOutcomeSkipped   AutoPrOutcomeType = "skipped"
	AutoPrOutcomeFailed    AutoPrOutcomeType = "failed"
)

type AutoPrOutcome struct {
	RepoUrl       string            `json:"repo_url"`
	Branch        string            `json:"branch,omitempty"`
	ComponentName string            `json:"component_name"`
	FixVersion    string            `json:"fix_version"`
	Outcome       AutoPrOutcomeType `json:"outcome"`
	PrUrl         string            `json:"pr_url,omitempty"`
	Reason        string            `json:"reason,omitempty"`
}

type AutoPrOutcomeService struct {
	client          *jfroghttpclient.JfrogHttpClient
	XrayDetails     auth.ServiceDetails
	ScopeProjectKey string
}

func NewAutoPrOutcomeService(client *jfroghttpclient.JfrogHttpClient) *AutoPrOutcomeService {
	return &AutoPrOutcomeService{client: client}
}

func (s *AutoPrOutcomeService) getUrl() string {
	return utils.AppendScopedProjectKeyParam(utils.AddTrailingSlashIfNeeded(s.XrayDetails.GetUrl())+xscutils.XscInXraySuffix+autoPrOutcomeApiSuffix, s.ScopeProjectKey)
}

func (s *AutoPrOutcomeService) Report(outcome AutoPrOutcome) error {
	requestBody, err := json.Marshal(outcome)
	if err != nil {
		return errorutils.CheckError(err)
	}
	httpClientDetails := s.XrayDetails.CreateHttpClientDetails()
	httpClientDetails.SetContentTypeApplicationJson()
	resp, body, err := s.client.SendPost(s.getUrl(), requestBody, &httpClientDetails)
	if err != nil {
		return errorutils.CheckError(err)
	}
	return errorutils.CheckResponseStatusWithBody(resp, body, http.StatusOK, http.StatusNoContent)
}
