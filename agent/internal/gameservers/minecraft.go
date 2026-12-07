package gameservers

import (
	"context"
	"crypto/sha1" //nolint:gosec // Mojang publishes SHA-1 checksums; used for integrity against the signed-over-TLS manifest.
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/proto/gamecatalog"
)

// HTTPDoer performs HTTP requests (*http.Client).
type HTTPDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

// NewHTTPClient returns a client that only follows redirects to the hosts of
// the template (checked per request by the caller via the Allowed field).
func NewHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			allowed, _ := req.Context().Value(allowedHostsKey{}).([]string)
			return gamecatalog.CheckDownloadURL(req.URL.String(), allowed)
		},
	}
}

type allowedHostsKey struct{}

const (
	maxManifestBytes = 8 << 20
	maxVersionBytes  = 1 << 20
)

var sha1Re = regexp.MustCompile(`^[0-9a-f]{40}$`)

// mojangManifest is the version_manifest_v2.json document.
type mojangManifest struct {
	Latest struct {
		Release string `json:"release"`
	} `json:"latest"`
	Versions []struct {
		ID   string `json:"id"`
		Type string `json:"type"`
		URL  string `json:"url"`
		SHA1 string `json:"sha1"`
	} `json:"versions"`
}

// mojangVersion is the per-version document.
type mojangVersion struct {
	Downloads struct {
		Server *struct {
			SHA1 string `json:"sha1"`
			Size int64  `json:"size"`
			URL  string `json:"url"`
		} `json:"server"`
	} `json:"downloads"`
}

// MinecraftSource resolves and downloads Minecraft server jars.
type MinecraftSource struct {
	HTTP     HTTPDoer
	MaxBytes int64
}

// ServerJar is a resolved server jar download.
type ServerJar struct {
	Version string
	URL     string
	SHA1    string
	Size    int64
}

func (m *MinecraftSource) get(ctx context.Context, url string, allowed []string, limit int64) ([]byte, error) {
	if err := gamecatalog.CheckDownloadURL(url, allowed); err != nil {
		return nil, err
	}
	ctx = context.WithValue(ctx, allowedHostsKey{}, allowed)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "zenitdeck-agent")
	resp, err := m.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("GET %s: response exceeds %d bytes", url, limit)
	}
	return b, nil
}

// Latest returns the latest release id.
func (m *MinecraftSource) Latest(ctx context.Context, mc *gamecatalog.Minecraft) (string, error) {
	man, err := m.manifest(ctx, mc)
	if err != nil {
		return "", err
	}
	if gamecatalog.ValidateVersion(man.Latest.Release) != nil || man.Latest.Release == "" {
		return "", errors.New("minecraft manifest: invalid latest release")
	}
	return man.Latest.Release, nil
}

func (m *MinecraftSource) manifest(ctx context.Context, mc *gamecatalog.Minecraft) (*mojangManifest, error) {
	b, err := m.get(ctx, mc.ManifestURL, mc.AllowedHosts, maxManifestBytes)
	if err != nil {
		return nil, err
	}
	var man mojangManifest
	if err := json.Unmarshal(b, &man); err != nil {
		return nil, fmt.Errorf("minecraft manifest: %w", err)
	}
	return &man, nil
}

// Resolve finds the server jar of version ("" / "latest" = latest
// release). The version document is verified against the SHA-1 in the
// manifest, so the jar checksum is anchored in the manifest.
func (m *MinecraftSource) Resolve(ctx context.Context, mc *gamecatalog.Minecraft, version string) (ServerJar, error) {
	if err := gamecatalog.ValidateVersion(version); err != nil {
		return ServerJar{}, err
	}
	man, err := m.manifest(ctx, mc)
	if err != nil {
		return ServerJar{}, err
	}
	if version == "" || version == "latest" {
		version = man.Latest.Release
	}
	for _, v := range man.Versions {
		if v.ID != version {
			continue
		}
		if !sha1Re.MatchString(v.SHA1) {
			return ServerJar{}, errors.New("minecraft manifest: invalid version checksum")
		}
		b, err := m.get(ctx, v.URL, mc.AllowedHosts, maxVersionBytes)
		if err != nil {
			return ServerJar{}, err
		}
		if sum := sha1.Sum(b); hex.EncodeToString(sum[:]) != v.SHA1 { //nolint:gosec
			return ServerJar{}, fmt.Errorf("minecraft %s: version document checksum mismatch", version)
		}
		var vd mojangVersion
		if err := json.Unmarshal(b, &vd); err != nil {
			return ServerJar{}, fmt.Errorf("minecraft %s: %w", version, err)
		}
		s := vd.Downloads.Server
		if s == nil {
			return ServerJar{}, fmt.Errorf("minecraft %s: no server download", version)
		}
		if !sha1Re.MatchString(s.SHA1) || s.Size <= 0 {
			return ServerJar{}, fmt.Errorf("minecraft %s: invalid server download metadata", version)
		}
		if s.Size > m.MaxBytes {
			return ServerJar{}, fmt.Errorf("minecraft %s: server jar exceeds %d bytes", version, m.MaxBytes)
		}
		if err := gamecatalog.CheckDownloadURL(s.URL, mc.AllowedHosts); err != nil {
			return ServerJar{}, err
		}
		return ServerJar{Version: version, URL: s.URL, SHA1: s.SHA1, Size: s.Size}, nil
	}
	return ServerJar{}, fmt.Errorf("%w: minecraft version %q not found", gamecatalog.ErrInvalid, version)
}

// Download streams the jar into w and verifies size and SHA-1. The caller
// must discard w's content on error.
func (m *MinecraftSource) Download(ctx context.Context, mc *gamecatalog.Minecraft, jar ServerJar, w io.Writer) error {
	if err := gamecatalog.CheckDownloadURL(jar.URL, mc.AllowedHosts); err != nil {
		return err
	}
	ctx = context.WithValue(ctx, allowedHostsKey{}, mc.AllowedHosts)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jar.URL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "zenitdeck-agent")
	resp, err := m.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download server jar: %s", resp.Status)
	}
	h := sha1.New() //nolint:gosec
	n, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(resp.Body, jar.Size+1))
	if err != nil {
		return err
	}
	if n != jar.Size {
		return fmt.Errorf("download server jar: size %d, expected %d", n, jar.Size)
	}
	if got := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, jar.SHA1) {
		return fmt.Errorf("download server jar: SHA-1 mismatch (got %s, expected %s)", got, jar.SHA1)
	}
	return nil
}
