package helper

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/Taskonimo/taskonimo-agent/internal/proto"
)

// The answers after which the helper cannot simply try again.
var (
	ErrRevoked      = errors.New("this computer is no longer connected to Taskonimo")
	ErrUpdateNeeded = errors.New("this helper is too old for the server")
)

// StatusError is any other refusal of the server.
type StatusError struct {
	Status     int
	Code       string // empty when the answer is not Taskonimo's, such as a page of a proxy in front of it
	RetryAfter time.Duration
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("the server answered %d %s", e.Status, e.Code)
}

// refused says that the server understood the request and will answer the same next time. Taskonimo
// names a code with every refusal; without one somebody else answered in its place, for example while
// it is being replaced by a new version, and the request must be sent again.
func refused(err error) bool {
	var s *StatusError
	return errors.As(err, &s) && s.Code != "" && s.Status >= 400 && s.Status < 500 && s.Status != http.StatusTooManyRequests && s.Status != http.StatusRequestTimeout
}

// Client speaks to one server.
type Client struct {
	Server, Token string
	HTTP          *http.Client
	Silence       time.Duration // a stream without a byte for so long is dead
}

func NewClient(server, token string) *Client {
	return &Client{
		Server: server, Token: token, Silence: 70 * time.Second,
		HTTP: &http.Client{
			// The token goes to the server it belongs to and nowhere else.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// CheckServer accepts https, and http only on this computer.
func CheckServer(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return "", fmt.Errorf("%q is not the address of a Taskonimo server", raw)
	}
	ip := net.ParseIP(u.Hostname())
	if u.Scheme != "https" && (u.Scheme != "http" || (u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()))) {
		return "", errors.New("the server's address must start with https://")
	}
	return u.Scheme + "://" + u.Host, nil
}

func (c *Client) request(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Server+path, r)
	if err != nil {
		return nil, err
	}
	req.Header.Set(proto.Header, proto.Version)
	req.Header.Set("User-Agent", "taskonimo-agent/"+Version)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode == http.StatusOK || res.StatusCode == http.StatusNoContent {
		return res, nil
	}
	defer func() { _ = res.Body.Close() }()
	var e proto.ErrorAnswer
	_ = json.NewDecoder(io.LimitReader(res.Body, 1<<16)).Decode(&e)
	switch {
	case res.StatusCode == http.StatusUnauthorized && e.Error != "":
		return nil, ErrRevoked
	case res.StatusCode == http.StatusUpgradeRequired && e.Error != "":
		return nil, ErrUpdateNeeded
	}
	secs, _ := strconv.Atoi(res.Header.Get("Retry-After"))
	return nil, &StatusError{Status: res.StatusCode, Code: e.Error, RetryAfter: time.Duration(secs) * time.Second}
}

// call sends one request and reads its answer into out; found is false for 204.
func (c *Client) call(ctx context.Context, path string, body, out any) (found bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if body == nil {
		body = struct{}{}
	}
	res, err := c.request(ctx, http.MethodPost, path, body)
	if err != nil {
		return false, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == http.StatusNoContent {
		return false, nil
	}
	return true, json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(out)
}

func (c *Client) Connect(ctx context.Context, in proto.ConnectRequest) (out proto.ConnectAnswer, err error) {
	_, err = c.call(ctx, "/agent/v1/connect", in, &out)
	return out, err
}

func (c *Client) Poll(ctx context.Context, deviceCode string) (out proto.PollAnswer, err error) {
	_, err = c.call(ctx, "/agent/v1/connect/poll", proto.PollRequest{DeviceCode: deviceCode}, &out)
	return out, err
}

// Sync tells what is here. Known and Agents are never sent as null.
func (c *Client) Sync(ctx context.Context, in proto.SyncRequest) (out proto.SyncAnswer, err error) {
	in.HelperVersion, in.Parallel, in.Chains, in.AsksModels = Version, true, true, true
	if in.Known == nil {
		in.Known = []string{}
	}
	if in.Agents == nil {
		in.Agents = []string{}
	}
	_, err = c.call(ctx, "/agent/v1/sync", in, &out)
	return out, err
}

// Claim answers nil when nothing waits for this computer. have are the runs it works on.
func (c *Client) Claim(ctx context.Context, have []string) (*proto.ClaimAnswer, error) {
	var out proto.ClaimAnswer
	found, err := c.call(ctx, "/agent/v1/claim", proto.ClaimRequest{Have: have}, &out)
	if err != nil || !found {
		return nil, err
	}
	if !validID(out.Run) { // it names files and is an argument of the agent
		return nil, errors.New("the server sent a run without a valid id")
	}
	return &out, nil
}

func (c *Client) Progress(ctx context.Context, run string, in proto.ProgressRequest) (out proto.ProgressAnswer, err error) {
	if in.Steps == nil {
		in.Steps = []proto.Step{}
	}
	_, err = c.call(ctx, "/agent/v1/runs/"+run+"/progress", in, &out)
	return out, err
}

func (c *Client) Finish(ctx context.Context, run string, in proto.FinishRequest) error {
	if in.Options == nil {
		in.Options = []string{}
	}
	_, err := c.call(ctx, "/agent/v1/runs/"+run+"/finish", in, &proto.FinishAnswer{})
	return err
}

// Listen reads the stream and calls look for every signal, until the stream ends.
func (c *Client) Listen(ctx context.Context, look func()) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	dead := time.AfterFunc(c.Silence, func() { cancel(errors.New("the connection went silent")) })
	defer dead.Stop()
	res, err := c.request(ctx, http.MethodGet, "/agent/v1/stream", nil)
	if err != nil {
		return errors.Join(err, context.Cause(ctx))
	}
	defer func() { _ = res.Body.Close() }()
	lines := bufio.NewScanner(res.Body)
	for lines.Scan() {
		dead.Reset(c.Silence)
		if bytes.HasPrefix(lines.Bytes(), []byte("data:")) {
			look()
		}
	}
	return errors.Join(lines.Err(), context.Cause(ctx))
}

func validID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		dash := i == 8 || i == 13 || i == 18 || i == 23
		if dash != (r == '-') || (!dash && (r < '0' || r > '9') && (r < 'a' || r > 'f')) {
			return false
		}
	}
	return true
}
