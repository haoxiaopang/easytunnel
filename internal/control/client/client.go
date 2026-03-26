package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"easytunnel/internal/model"
)

type Client struct {
	baseURL    string
	httpClient *http.Client
	nodeID     string
	authToken  string
}

type RequestError struct {
	StatusCode int
	Message    string
}

func (e *RequestError) Error() string {
	if e == nil {
		return "request failed"
	}
	if e.Message == "" {
		return fmt.Sprintf("request failed: status=%d", e.StatusCode)
	}
	return fmt.Sprintf("request failed: status=%d: %s", e.StatusCode, e.Message)
}

func IsStatusError(err error, statusCode int) bool {
	var requestErr *RequestError
	return errors.As(err, &requestErr) && requestErr.StatusCode == statusCode
}

func New(baseURL string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		httpClient: &http.Client{
			Timeout: 15 * time.Second,
		},
	}
}

func (c *Client) SetCredentials(nodeID, authToken string) {
	c.nodeID = nodeID
	c.authToken = authToken
}

func (c *Client) Register(ctx context.Context, req model.RegisterRequest) (*model.RegisterResponse, error) {
	var resp model.RegisterResponse
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/auth/register", req, &resp, false); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) Heartbeat(ctx context.Context, req model.HeartbeatRequest) (*model.HeartbeatResponse, error) {
	var resp model.HeartbeatResponse
	endpoint := path.Join("/api/v1/nodes", c.nodeID, "heartbeat")
	if err := c.doJSON(ctx, http.MethodPost, endpoint, req, &resp, true); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) CurrentConfig(ctx context.Context, version int64) (*model.ConfigResponse, bool, error) {
	requestURL, err := url.Parse(c.resolveURL("/api/v1/config/current"))
	if err != nil {
		return nil, false, err
	}
	if version > 0 {
		query := requestURL.Query()
		query.Set("version", fmt.Sprintf("%d", version))
		requestURL.RawQuery = query.Encode()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL.String(), nil)
	if err != nil {
		return nil, false, err
	}
	c.applyAuth(req, true)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		return nil, false, nil
	}
	if resp.StatusCode >= 300 {
		message, readErr := readError(resp.Body)
		if readErr != nil {
			return nil, false, &RequestError{StatusCode: resp.StatusCode}
		}
		return nil, false, &RequestError{StatusCode: resp.StatusCode, Message: message}
	}

	var payload model.ConfigResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, false, err
	}
	return &payload, true, nil
}

func (c *Client) SelectExitNode(ctx context.Context, req model.ExitNodeSelectionRequest) (*model.ExitNodeSelectionResponse, error) {
	var resp model.ExitNodeSelectionResponse
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/exit-node/select", req, &resp, true); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) Unregister(ctx context.Context) error {
	endpoint := path.Join("/api/v1/nodes", c.nodeID)
	return c.doJSON(ctx, http.MethodDelete, endpoint, nil, nil, true)
}

func (c *Client) doJSON(ctx context.Context, method, relativePath string, requestBody any, responseBody any, auth bool) error {
	var body io.Reader
	if requestBody != nil {
		payload, err := json.Marshal(requestBody)
		if err != nil {
			return err
		}
		body = bytes.NewReader(payload)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.resolveURL(relativePath), body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	c.applyAuth(req, auth)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		message, readErr := readError(resp.Body)
		if readErr != nil {
			return &RequestError{StatusCode: resp.StatusCode}
		}
		return &RequestError{StatusCode: resp.StatusCode, Message: message}
	}

	if responseBody == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(responseBody)
}

func (c *Client) applyAuth(req *http.Request, auth bool) {
	if !auth {
		return
	}
	req.Header.Set("X-Node-ID", c.nodeID)
	req.Header.Set("X-Node-Token", c.authToken)
}

func (c *Client) resolveURL(relative string) string {
	parsed, err := url.Parse(c.baseURL)
	if err != nil {
		return c.baseURL + relative
	}
	parsed.Path = path.Join(parsed.Path, relative)
	return parsed.String()
}

func readError(body io.Reader) (string, error) {
	var payload map[string]string
	if err := json.NewDecoder(body).Decode(&payload); err != nil {
		return "", err
	}
	if payload["error"] == "" {
		return "unknown error", nil
	}
	return payload["error"], nil
}
