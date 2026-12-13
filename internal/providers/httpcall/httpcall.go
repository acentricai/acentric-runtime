// Package httpcall is one call of a provider over HTTP: the request is sent and
// the answer is read whole. A provider that answers as a stream of events is read to the end of
// the stream; nothing is given of it meanwhile.
//
// A call may take a full day for persistent reasoning, otherwise MaxCall when read whole, MaxStream
// when it comes as a stream, and a stream is given up when it sends nothing for StreamIdle.
package httpcall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
)

const (
	// MaxCall limits ordinary requests read whole.
	MaxCall = 15 * time.Minute
	// MaxStream is the longest a call that comes as a stream may take.
	MaxStream = 60 * time.Minute
	// StreamIdle is the longest a stream may send nothing. A long answer is long; a quiet one is lost.
	StreamIdle = 5 * time.Minute
	// checkWait is the longest a provider is waited for when a credential is checked.
	checkWait = 30 * time.Second
	// maxResponseBytes caps response body buffering to prevent OOM from runaway streams or proxies.
	maxResponseBytes = 64 << 20
)

// streamIdle is StreamIdle, or what a test set in its place.
var streamIdle atomic.Int64

func init() { streamIdle.Store(int64(StreamIdle)) }

// SetStreamIdle sets how long a stream may send nothing, for a test; it returns what it was.
func SetStreamIdle(d time.Duration) time.Duration {
	return time.Duration(streamIdle.Swap(int64(d)))
}

// Client is the HTTP client a provider uses when it is given none: one with no timeout of its
// own, since a call's limits are this package's.
func Client() *http.Client { return &http.Client{} }

// Request is one call of a provider.
type Request struct {
	// Label names the provider in a failure, such as "OpenAI".
	Label   string
	URL     string
	Headers map[string]string
	Body    any
	// Streamed says the answer comes as a stream of events.
	Streamed bool
	// Persistent requests may run for a full reasoning window.
	Persistent bool
}

// Answer is what a provider answered, read whole.
type Answer struct {
	Status int
	Header http.Header
	Text   []byte
}

// OK says the answer is a 2xx.
func (a Answer) OK() bool { return a.Status >= 200 && a.Status < 300 }

// JSON is the answer as JSON, or nil when it is not JSON.
func (a Answer) JSON() any {
	if len(bytes.TrimSpace(a.Text)) == 0 {
		return nil
	}
	var v any
	if json.Unmarshal(a.Text, &v) != nil {
		return nil
	}
	return v
}

var (
	errLong     = errors.New("took too long")
	errQuiet    = errors.New("went quiet")
	errTooLarge = errors.New("response too large")
)

// Post makes a call. A call the caller cancels ends with the context's error, which is no
// failure of the provider's; a call that took too long, went quiet or did not get through ends
// with a ProviderError of kind network that may be made again.
func Post(ctx context.Context, client *http.Client, req Request) (Answer, error) {
	if client == nil {
		client = Client()
	}
	body, err := json.Marshal(req.Body)
	if err != nil {
		return Answer{}, err
	}
	call, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	limit := MaxCall
	if req.Persistent {
		limit = 24 * time.Hour
	} else if req.Streamed {
		limit = MaxStream
	}
	longest := time.AfterFunc(limit, func() { stop(errLong) })
	defer longest.Stop()

	httpReq, err := http.NewRequestWithContext(call, http.MethodPost, req.URL, bytes.NewReader(body))
	if err != nil {
		return Answer{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	for name, value := range req.Headers {
		httpReq.Header.Set(name, value)
	}

	failed := func(err error) error {
		// Whoever asked for the call stopped it: that is theirs to say, not a failure of the call.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch context.Cause(call) {
		case errLong:
			return &providers.ProviderError{Kind: protocol.FailureNetwork, Retryable: true,
				Message: fmt.Sprintf("the %s call took too long", req.Label)}
		case errQuiet:
			return &providers.ProviderError{Kind: protocol.FailureNetwork, Retryable: true,
				Message: fmt.Sprintf("the %s call sent nothing for %d seconds", req.Label, int(time.Duration(streamIdle.Load()).Seconds()))}
		}
		if errors.Is(err, errTooLarge) {
			return &providers.ProviderError{Kind: protocol.FailureOther, Retryable: false,
				Message: fmt.Sprintf("the %s response exceeded %d bytes", req.Label, maxResponseBytes)}
		}
		return &providers.ProviderError{Kind: protocol.FailureNetwork, Retryable: true,
			Message: fmt.Sprintf("the %s call did not get through: %v", req.Label, err)}
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		return Answer{}, failed(err)
	}
	defer resp.Body.Close()
	answer := Answer{Status: resp.StatusCode, Header: resp.Header}
	if req.Streamed && answer.OK() {
		answer.Text, err = readWatched(resp.Body, maxResponseBytes, func() { stop(errQuiet) })
	} else {
		answer.Text, err = readLimited(resp.Body, maxResponseBytes)
	}
	if err != nil {
		return Answer{}, failed(err)
	}
	return answer, nil
}

func readLimited(body io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, errTooLarge
	}
	return b, nil
}

// readWatched reads a stream whole up to limit bytes, and calls quiet when it sends nothing for too long.
func readWatched(body io.Reader, limit int64, quiet func()) ([]byte, error) {
	idle := time.Duration(streamIdle.Load())
	timer := time.AfterFunc(idle, quiet)
	defer timer.Stop()
	var buf bytes.Buffer
	chunk := make([]byte, 32*1024)
	for {
		n, err := body.Read(chunk)
		if n > 0 {
			if int64(buf.Len()+n) > limit {
				return nil, errTooLarge
			}
			buf.Write(chunk[:n])
			timer.Reset(idle)
		}
		if err == io.EOF {
			return buf.Bytes(), nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// Check asks a provider whether it takes a credential, by a request that costs nothing: its
// list of models. It fails with kind auth when the provider does not take it, network when the
// provider could not be reached, and other when it answered with another failure.
func Check(ctx context.Context, client *http.Client, label, url string, headers map[string]string) error {
	if client == nil {
		client = Client()
	}
	ctx, cancel := context.WithTimeout(ctx, checkWait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return &providers.ProviderError{Kind: protocol.FailureInvalidRequest, Message: err.Error()}
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		return &providers.ProviderError{Kind: protocol.FailureNetwork, Retryable: true,
			Message: fmt.Sprintf("%s could not be reached to check the key: %v", label, err)}
	}
	// Drain a small body so HTTP/1.1 keep-alive connections can be reused.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return &providers.ProviderError{Kind: protocol.FailureAuth,
			Message: fmt.Sprintf("%s refused the key: it is not one it takes", label)}
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return &providers.ProviderError{Kind: protocol.FailureOther, Retryable: true,
			Message: fmt.Sprintf("%s answered %d when the key was checked", label, resp.StatusCode)}
	}
	return nil
}

// RetryAfter is how long a provider said to wait, in milliseconds, or 0 when it did not say:
// `retry-after-ms`, or `retry-after` in seconds or as an HTTP date.
func RetryAfter(h http.Header) int64 {
	if h == nil {
		return 0
	}
	if raw := strings.TrimSpace(h.Get("retry-after-ms")); raw != "" {
		if ms, err := strconv.ParseFloat(raw, 64); err == nil && ms >= 0 {
			return int64(ms + 0.5)
		}
	}
	raw := strings.TrimSpace(h.Get("retry-after"))
	if raw == "" {
		return 0
	}
	if secs, err := strconv.ParseFloat(raw, 64); err == nil && secs >= 0 {
		return int64(secs*1000 + 0.5)
	}
	if at, err := http.ParseTime(raw); err == nil {
		return max(0, time.Until(at).Milliseconds())
	}
	return 0
}

var (
	sseDataPrefix = []byte("data:")
	sseDoneMarker = []byte("[DONE]")
)

// Events are the JSON objects a stream of server-sent events carries, in order. An event whose
// data is not JSON fails the call (it may be made again); one that is not an object is left out.
func Events(text []byte, label string) ([]map[string]any, error) {
	var (
		found     []map[string]any
		firstData []byte
		multiBuf  bytes.Buffer
		dataLines int
	)
	flush := func() error {
		if dataLines == 0 {
			return nil
		}
		var payload []byte
		if dataLines == 1 {
			payload = firstData
		} else {
			payload = multiBuf.Bytes()
		}
		firstData = nil
		multiBuf.Reset()
		dataLines = 0
		if len(payload) == 0 || bytes.Equal(payload, sseDoneMarker) {
			return nil
		}
		var event any
		if err := json.Unmarshal(payload, &event); err != nil {
			return &providers.ProviderError{Kind: protocol.FailureOther, Retryable: true,
				Message: label + " sent an event that is not JSON"}
		}
		if obj, ok := event.(map[string]any); ok {
			found = append(found, obj)
		}
		return nil
	}

	rem := text
	for len(rem) > 0 {
		var line []byte
		if nl := bytes.IndexByte(rem, '\n'); nl >= 0 {
			line = rem[:nl]
			rem = rem[nl+1:]
		} else {
			line = rem
			rem = nil
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if len(line) == 0 {
			if err := flush(); err != nil {
				return nil, err
			}
			continue
		}
		if rest, ok := bytes.CutPrefix(line, sseDataPrefix); ok {
			if len(rest) > 0 && rest[0] == ' ' {
				rest = rest[1:]
			}
			switch dataLines {
			case 0:
				firstData = rest
			case 1:
				multiBuf.Write(firstData)
				multiBuf.WriteByte('\n')
				multiBuf.Write(rest)
			default:
				multiBuf.WriteByte('\n')
				multiBuf.Write(rest)
			}
			dataLines++
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return found, nil
}
