package core

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"
)

const (
	connectorHTTPTimeout     = 5 * time.Second
	maxConnectorResponseSize = 64 << 10
)

var errConnectorResponseTooLarge = errors.New("Nearic connector response too large")

func newConnectorHTTPClient(client *http.Client) *http.Client {
	configured := http.Client{}
	if client != nil {
		configured = *client
	}
	configured.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	if configured.Timeout <= 0 || configured.Timeout > connectorHTTPTimeout {
		configured.Timeout = connectorHTTPTimeout
	}
	return &configured
}

func validHTTPSURL(endpoint *url.URL) bool {
	return endpoint != nil && endpoint.Scheme == "https" && endpoint.Hostname() != "" &&
		endpoint.User == nil && endpoint.Opaque == "" && endpoint.Fragment == ""
}

func readConnectorResponse(reader io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(reader, maxConnectorResponseSize+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxConnectorResponseSize {
		return nil, errConnectorResponseTooLarge
	}
	return body, nil
}
