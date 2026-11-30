package provider

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// plexClientIdentifier is the plugin's stable Plex client identity. Changing
	// it changes which sessions the plugin recognizes as its own and can
	// invalidate existing Plex authorizations, so it must not be derived from
	// mutable installation state.
	plexClientIdentifier = "silo-plex-watch-sync"
	plexProduct          = "Silo Plex Watch Sync"
	plexDefaultTVBaseURL = "https://plex.tv"
	maxResponseBytes     = 32 << 20
	defaultRetryAfter    = 60 * time.Second
)

// plexGUID is one entry of a Plex item's Guid array.
type plexGUID struct {
	ID string `json:"id" xml:"id,attr"`
}

// plexItem is the subset of a Plex metadata entry the plugin reads.
type plexItem struct {
	RatingKey            string     `json:"ratingKey" xml:"ratingKey,attr"`
	Type                 string     `json:"type" xml:"type,attr"`
	Title                string     `json:"title" xml:"title,attr"`
	Year                 int        `json:"year" xml:"year,attr"`
	GUID                 string     `json:"guid" xml:"guid,attr"`
	GUIDs                []plexGUID `json:"Guid" xml:"Guid"`
	GrandparentRatingKey string     `json:"grandparentRatingKey" xml:"grandparentRatingKey,attr"`
	GrandparentKey       string     `json:"grandparentKey" xml:"grandparentKey,attr"`
	GrandparentTitle     string     `json:"grandparentTitle" xml:"grandparentTitle,attr"`
	GrandparentGUID      string     `json:"grandparentGuid" xml:"grandparentGuid,attr"`
	GrandparentGUIDs     []plexGUID `json:"GrandparentGuid"`
	// GrandparentYear is not a Plex field. It is filled from the show row so
	// Silo can use the series year when no external ID matches.
	GrandparentYear int   `json:"-" xml:"-"`
	ParentIndex     int   `json:"parentIndex" xml:"parentIndex,attr"`
	Index           int   `json:"index" xml:"index,attr"`
	ViewCount       int   `json:"viewCount" xml:"viewCount,attr"`
	LastViewedAt    int64 `json:"lastViewedAt" xml:"lastViewedAt,attr"`
	ViewOffset      int64 `json:"viewOffset" xml:"viewOffset,attr"`
	Duration        int64 `json:"duration" xml:"duration,attr"`
}

// plexNumericID accepts Plex's numeric account IDs whether the server encodes
// them as JSON numbers (the common case) or numeric strings (the documented
// /status/sessions shape). A non-numeric value cannot be compared to an
// account ID and is left zero so the session is never misattributed.
type plexNumericID int64

func (id *plexNumericID) UnmarshalJSON(data []byte) error {
	text := strings.TrimSpace(string(data))
	if text == "" || text == "null" || text == `""` {
		*id = 0
		return nil
	}
	value, err := strconv.ParseInt(strings.Trim(text, `"`), 10, 64)
	if err != nil {
		*id = 0
		return nil
	}
	*id = plexNumericID(value)
	return nil
}

type plexConnection struct {
	Protocol string `json:"protocol" xml:"protocol,attr"`
	URI      string `json:"uri" xml:"uri,attr"`
	Relay    bool   `json:"relay" xml:"relay,attr"`
}

type plexResource struct {
	Name              string           `json:"name" xml:"name,attr"`
	ClientIdentifier  string           `json:"clientIdentifier" xml:"clientIdentifier,attr"`
	Provides          string           `json:"provides" xml:"provides,attr"`
	Owned             bool             `json:"owned" xml:"owned,attr"`
	AccessToken       string           `json:"accessToken" xml:"accessToken,attr"`
	Connections       []plexConnection `json:"connections" xml:"-"`
	LegacyConnections []plexConnection `json:"Connection" xml:"Connection"`
}

type plexContainer struct {
	MediaContainer struct {
		Size              int        `json:"size" xml:"size,attr"`
		TotalSize         int        `json:"totalSize" xml:"totalSize,attr"`
		Offset            int        `json:"offset" xml:"offset,attr"`
		MachineIdentifier string     `json:"machineIdentifier" xml:"machineIdentifier,attr"`
		Metadata          []plexItem `json:"Metadata" xml:"Metadata"`
		Directory         []struct {
			Key   string `json:"key" xml:"key,attr"`
			Type  string `json:"type" xml:"type,attr"`
			Title string `json:"title" xml:"title,attr"`
		} `json:"Directory"`
	} `json:"MediaContainer" xml:"MediaContainer"`
	Resources []plexResource `json:"resources" xml:"resources"`
}

// statusError is an HTTP failure. Error() never carries the response body or
// the request URL, which may hold a Plex token or a Home PIN.
type statusError struct {
	status     int
	retryAfter time.Duration
}

func (e *statusError) Error() string { return fmt.Sprintf("plex http %d", e.status) }

// transportError hides the request URL of a transport failure.
type transportError struct{ cause error }

func (e *transportError) Error() string { return "plex request failed" }
func (e *transportError) Is(target error) bool {
	return errors.Is(e.cause, target)
}

type decodeError struct{}

func (decodeError) Error() string { return "plex returned an unreadable response" }

func newHTTPClient(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	transport.Proxy = nil
	return &http.Client{Timeout: timeout, CheckRedirect: checkRedirect, Transport: transport}
}

// checkRedirect drops the token when a redirect leaves the original host or
// downgrades from HTTPS, as Silo's own Plex client does.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("too many redirects")
	}
	origin := via[0].URL
	if !strings.EqualFold(origin.Scheme, req.URL.Scheme) || !strings.EqualFold(origin.Host, req.URL.Host) {
		req.Header.Del("X-Plex-Token")
	}
	return nil
}

// decodeBody accepts JSON and, for the plex.tv endpoints that still answer
// in XML whatever Accept says, XML.
func decodeBody(data []byte, out any) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return decodeError{}
	}
	var err error
	if trimmed[0] == '<' {
		err = xml.Unmarshal(trimmed, out)
	} else {
		err = json.Unmarshal(trimmed, out)
	}
	if err != nil {
		return decodeError{}
	}
	return nil
}

func parseRetryAfter(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return defaultRetryAfter
	}
	if seconds, err := strconv.Atoi(value); err == nil && seconds > 0 {
		return time.Duration(min(int64(seconds), math.MaxInt64/int64(time.Second))) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		if wait := time.Until(at); wait > 0 {
			return wait
		}
	}
	return defaultRetryAfter
}

// validatePlexURL accepts an absolute http(s) URL without credentials and
// returns it without a trailing slash.
func isLocalPlexURL(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil || parsed == nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	ip := net.ParseIP(host)
	return (ip != nil && (ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast())) || host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || !strings.Contains(host, ".")
}

func validatePlexURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	parsed, err := url.Parse(raw)
	if err != nil || parsed == nil || parsed.Host == "" || parsed.User != nil || parsed.Opaque != "" ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Path != "" && parsed.Path != "/" {
		return "", errors.New("invalid Plex URL")
	}
	if parsed.Scheme == "http" && !isLocalPlexURL(parsed.String()) {
		return "", errors.New("cleartext Plex URLs must use a private or local host")
	}
	port := parsed.Port()
	host := strings.ToLower(parsed.Hostname())
	if port == "" && host != "localhost" && !strings.HasSuffix(host, ".localhost") && !strings.HasSuffix(host, ".local") {
		return "", errors.New("missing explicit port in the Plex resource URL")
	}
	parsed.Host = net.JoinHostPort(host, port)
	return strings.TrimRight(parsed.String(), "/"), nil
}
