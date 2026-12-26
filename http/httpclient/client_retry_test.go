package httpclient

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jfrog/jfrog-client-go/utils/io/httputils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// trackingTransport counts open client connections and records whether each response body was closed.
type trackingTransport struct {
	transport *http.Transport
	openConns atomic.Int64
	mu        sync.Mutex
	bodies    []*trackedBody
}

func newTrackingTransport() *trackingTransport {
	tt := &trackingTransport{}
	dialer := &net.Dialer{}
	tt.transport = &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			tt.openConns.Add(1)
			return &trackedConn{Conn: conn, onClose: func() { tt.openConns.Add(-1) }}, nil
		},
	}
	return tt
}

func (tt *trackingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := tt.transport.RoundTrip(req)
	if err != nil {
		return resp, err
	}
	body := &trackedBody{ReadCloser: resp.Body, status: resp.StatusCode}
	tt.mu.Lock()
	tt.bodies = append(tt.bodies, body)
	tt.mu.Unlock()
	resp.Body = body
	return resp, nil
}

func (tt *trackingTransport) unclosedBodies() (statuses []int) {
	tt.mu.Lock()
	defer tt.mu.Unlock()
	for _, body := range tt.bodies {
		if !body.closed.Load() {
			statuses = append(statuses, body.status)
		}
	}
	return
}

type trackedConn struct {
	net.Conn
	once    sync.Once
	onClose func()
}

func (c *trackedConn) Close() error {
	c.once.Do(c.onClose)
	return c.Conn.Close()
}

type trackedBody struct {
	io.ReadCloser
	status int
	closed atomic.Bool
}

func (b *trackedBody) Close() error {
	b.closed.Store(true)
	return b.ReadCloser.Close()
}

// retryCaller sends a request the way a caller of the given API would and returns what that caller sees.
// When the API hands back an open body, the caller reads it and closes it.
type retryCaller struct {
	name  string
	isGet bool
	call  func(client *HttpClient, url string) (resp *http.Response, body string, err error)
}

func readAndClose(t *testing.T, resp *http.Response) string {
	if resp == nil || resp.Body == nil {
		return ""
	}
	body, err := io.ReadAll(resp.Body)
	assert.NoError(t, err)
	assert.NoError(t, resp.Body.Close())
	return string(body)
}

func retryCallers(t *testing.T) []retryCaller {
	return []retryCaller{
		{name: "SendPostLeaveBodyOpen", call: func(client *HttpClient, url string) (*http.Response, string, error) {
			resp, err := client.SendPostLeaveBodyOpen(url, []byte("items.find()"), httputils.HttpClientDetails{}, "")
			return resp, readAndClose(t, resp), err
		}},
		{name: "Stream", isGet: true, call: func(client *HttpClient, url string) (*http.Response, string, error) {
			resp, _, _, err := client.Stream(url, httputils.HttpClientDetails{}, "")
			return resp, readAndClose(t, resp), err
		}},
		{name: "ReadRemoteFile", isGet: true, call: func(client *HttpClient, url string) (*http.Response, string, error) {
			reader, resp, err := client.ReadRemoteFile(url, httputils.HttpClientDetails{})
			if reader == nil {
				return resp, readAndClose(t, resp), err
			}
			body, readErr := io.ReadAll(reader)
			assert.NoError(t, readErr)
			assert.NoError(t, reader.Close())
			return resp, string(body), err
		}},
		{name: "SendGet", isGet: true, call: func(client *HttpClient, url string) (*http.Response, string, error) {
			resp, body, _, err := client.SendGet(url, true, httputils.HttpClientDetails{}, "")
			return resp, string(body), err
		}},
	}
}

func TestSendRetryReleasesFailedResponses(t *testing.T) {
	const retries = 3
	cases := []struct {
		name string
		// statuses are returned in order, one per attempt. The last one repeats.
		statuses         []int
		redirect         bool
		getOnly          bool
		expectedStatus   int
		expectedBody     string
		expectErr        bool
		expectedAttempts int
	}{
		{name: "success without retry", statuses: []int{http.StatusOK}, expectedStatus: http.StatusOK, expectedBody: "ok", expectedAttempts: 1},
		{name: "503 then success", statuses: []int{http.StatusServiceUnavailable, http.StatusBadGateway, http.StatusOK}, expectedStatus: http.StatusOK, expectedBody: "ok", expectedAttempts: 3},
		{name: "429 then success", statuses: []int{http.StatusTooManyRequests, http.StatusOK}, expectedStatus: http.StatusOK, expectedBody: "ok", expectedAttempts: 2},
		{name: "retries exhausted", statuses: []int{http.StatusServiceUnavailable}, expectedStatus: http.StatusServiceUnavailable, expectedBody: "unavailable", expectErr: true, expectedAttempts: retries + 1},
		{name: "redirect then 503 then success", statuses: []int{http.StatusServiceUnavailable, http.StatusOK}, redirect: true, getOnly: true, expectedStatus: http.StatusOK, expectedBody: "ok", expectedAttempts: 2},
	}

	for _, caller := range retryCallers(t) {
		for _, tc := range cases {
			if tc.getOnly && !caller.isGet {
				continue
			}
			t.Run(caller.name+"/"+tc.name, func(t *testing.T) {
				var attempts atomic.Int64
				mux := http.NewServeMux()
				mux.HandleFunc("/target", func(w http.ResponseWriter, r *http.Request) {
					i := int(attempts.Add(1)) - 1
					status := tc.statuses[min(i, len(tc.statuses)-1)]
					w.WriteHeader(status)
					if status == http.StatusOK {
						_, _ = w.Write([]byte("ok"))
					} else {
						_, _ = w.Write([]byte("unavailable"))
					}
				})
				mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, "/target", http.StatusFound)
				})
				server := httptest.NewServer(mux)
				t.Cleanup(server.Close)

				transport := newTrackingTransport()
				client, err := ClientBuilder().SetHttpClient(&http.Client{Transport: transport}).SetRetries(retries).Build()
				require.NoError(t, err)

				path := "/target"
				if tc.redirect {
					path = "/redirect"
				}
				resp, body, err := caller.call(client, server.URL+path)

				if tc.expectErr {
					assert.Error(t, err)
				} else {
					assert.NoError(t, err)
				}
				if resp != nil {
					assert.Equal(t, tc.expectedStatus, resp.StatusCode)
					assert.Equal(t, tc.expectedBody, body)
				} else {
					// ReadRemoteFile drops the response when retries are exhausted.
					assert.True(t, tc.expectErr, "response must be returned on success")
				}
				assert.EqualValues(t, tc.expectedAttempts, attempts.Load())

				assert.Empty(t, transport.unclosedBodies(), "response bodies left open (by status)")
				transport.transport.CloseIdleConnections()
				assert.Eventually(t, func() bool { return transport.openConns.Load() == 0 }, 2*time.Second, 10*time.Millisecond,
					"client connections left open: %d", transport.openConns.Load())
			})
		}
	}
}
