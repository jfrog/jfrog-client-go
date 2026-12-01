package services

import (
	"fmt"
	"net/http"

	"github.com/jfrog/jfrog-client-go/auth"
	"github.com/jfrog/jfrog-client-go/utils/errorutils"
	"github.com/jfrog/jfrog-client-go/utils/io/httputils"
)

type AuthResponseError struct {
	StatusCode int
	Api        string
	Body       []byte
}

func (e *AuthResponseError) Error() string {
	message := fmt.Sprintf("GET %s: authentication or authorization failed: %d %s", e.Api, e.StatusCode, http.StatusText(e.StatusCode))
	if len(e.Body) > 0 {
		message += "\n" + errorutils.GenerateErrorString(e.Body)
	}
	return message
}

// Only the token is sent, so other credentials can't authenticate the request instead of it, and never no credentials,
// because the version API also answers anonymous requests.
func tokenOnlyHttpDetails(details auth.ServiceDetails, api string) (*httputils.HttpClientDetails, error) {
	accessToken := details.GetAccessToken()
	if accessToken == "" {
		return nil, errorutils.CheckErrorf("GET %s: no access token to send", api)
	}
	return &httputils.HttpClientDetails{AccessToken: accessToken}, nil
}

func checkResponse(resp *http.Response, body []byte, api string) error {
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return errorutils.CheckError(&AuthResponseError{StatusCode: resp.StatusCode, Api: api, Body: body})
	}
	return errorutils.CheckResponseStatusWithBody(resp, body, http.StatusOK)
}
