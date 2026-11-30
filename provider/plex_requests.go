package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"
)

type limiter struct {
	mu      sync.Mutex
	edits   []time.Time
	blocked time.Time
}

func (s *Server) limiter(key string) *limiter {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.limiters[key] == nil {
		s.limiters[key] = &limiter{}
	}
	return s.limiters[key]
}
func (l *limiter) take(now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Before(l.blocked) {
		return l.blocked.Sub(now)
	}
	kept := l.edits[:0]
	for _, t := range l.edits {
		if now.Sub(t) < time.Minute {
			kept = append(kept, t)
		}
	}
	l.edits = kept
	if len(l.edits) >= 6 {
		wait := l.edits[0].Add(time.Minute).Sub(now)
		l.blocked = now.Add(wait)
		return wait
	}
	l.edits = append(l.edits, now)
	return 0
}
func (s *Server) request(ctx context.Context, method, endpoint, token string, q url.Values, body any, out any, responseHeaders ...*http.Header) error {
	var reader io.Reader
	if body != nil {
		b, e := json.Marshal(body)
		if e != nil {
			s.logger.WarnContext(ctx, "Plex request body could not be encoded", "component", "http", "service", "plex", "operation", "request", "reason", "request_encode_failed")
			return errors.New("could not encode the Plex request")
		}
		reader = bytes.NewReader(b)
	}
	if len(q) > 0 {
		endpoint += "?" + q.Encode()
	}
	req, e := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if e != nil {
		s.logger.WarnContext(ctx, "Plex request could not be created", "component", "http", "service", "plex", "operation", "request", "reason", "request_creation_failed", "method", method)
		return errors.New("could not create the Plex request")
	}
	return s.sendPlexRequest(req, "application/json", token, out, responseHeaders...)
}

// requestServerDate sends a body-less request and returns its HTTP Date header.
// A zero time means the header was missing or invalid.
func (s *Server) requestServerDate(ctx context.Context, method, endpoint, token string, q url.Values) (time.Time, error) {
	var headers http.Header
	if err := s.request(ctx, method, endpoint, token, q, nil, nil, &headers); err != nil {
		return time.Time{}, err
	}
	at, err := http.ParseTime(headers.Get("Date"))
	if err != nil {
		return time.Time{}, nil
	}
	return at.UTC(), nil
}

func (s *Server) requestXML(ctx context.Context, endpoint, token string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		s.logger.WarnContext(ctx, "Plex request could not be created", "component", "http", "service", "plex", "operation", "request_xml", "reason", "request_creation_failed", "method", http.MethodGet)
		return errors.New("could not create the Plex request")
	}
	return s.sendPlexRequest(req, "application/xml", token, out)
}

func (s *Server) sendPlexRequest(req *http.Request, accept, token string, out any, responseHeader ...*http.Header) error {
	var header *http.Header
	if len(responseHeader) > 0 {
		header = responseHeader[0]
	}
	return s.sendPlexRequestHeader(req, accept, token, out, header)
}

func (s *Server) sendPlexRequestHeader(req *http.Request, accept, token string, out any, header *http.Header) error {
	started := time.Now()
	req.Header.Set("Accept", accept)
	req.Header.Set("X-Plex-Client-Identifier", plexClientIdentifier)
	req.Header.Set("X-Plex-Product", plexProduct)
	req.Header.Set("X-Plex-Version", "1")
	if token != "" {
		req.Header.Set("X-Plex-Token", token)
	}
	if req.Body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	var requestBody []byte
	if s.captureDiagnosticPayloads(req.Context()) {
		requestBody = diagnosticRequestBody(req)
	}
	resp, e := s.http.Do(req)
	if e != nil {
		s.logHTTP(req.Context(), "plex", "request", req, 0, 0, started, e, diagnosticHTTPPayload(req, requestBody, nil, ""))
		return &transportError{cause: e}
	}
	defer resp.Body.Close()
	if header != nil {
		*header = resp.Header.Clone()
	}
	responsePayload := func(data []byte) httpDiagnosticPayload {
		payload := diagnosticHTTPPayload(req, requestBody, data, resp.Header.Get("Content-Type"))
		payload.serviceVersion = resp.Header.Get("X-Plex-Version")
		return payload
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// Keep a bounded response copy only for optional redacted diagnostics.
		responseBody, _ := io.ReadAll(io.LimitReader(resp.Body, diagnosticPayloadLimit+1))
		se := &statusError{status: resp.StatusCode}
		s.logHTTP(req.Context(), "plex", "request", req, resp.StatusCode, responseContentLength(resp), started, se, responsePayload(responseBody))
		if resp.StatusCode == http.StatusTooManyRequests {
			se.retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"))
		}
		return se
	}
	if out == nil {
		var responseBody []byte
		if s.captureDiagnosticPayloads(req.Context()) {
			responseBody, _ = io.ReadAll(io.LimitReader(resp.Body, diagnosticPayloadLimit+1))
		}
		s.logHTTP(req.Context(), "plex", "request", req, resp.StatusCode, responseContentLength(resp), started, nil, responsePayload(responseBody))
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		s.logHTTP(req.Context(), "plex", "request", req, resp.StatusCode, 0, started, err, responsePayload(nil))
		return &transportError{cause: err}
	}
	if len(data) > maxResponseBytes {
		s.logHTTP(req.Context(), "plex", "request", req, resp.StatusCode, len(data), started, decodeError{}, responsePayload(data))
		return decodeError{}
	}
	if accept == "application/xml" {
		if err := xml.Unmarshal(data, out); err != nil {
			s.logHTTP(req.Context(), "plex", "request", req, resp.StatusCode, len(data), started, decodeError{}, responsePayload(data))
			return decodeError{}
		}
		s.logHTTP(req.Context(), "plex", "request", req, resp.StatusCode, len(data), started, nil, responsePayload(data))
		return nil
	}
	if err := decodeBody(data, out); err != nil {
		s.logHTTP(req.Context(), "plex", "request", req, resp.StatusCode, len(data), started, err, responsePayload(data))
		return err
	}
	s.logHTTP(req.Context(), "plex", "request", req, resp.StatusCode, len(data), started, nil, responsePayload(data))
	return nil
}
