package conan

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// DefaultPyPI is where the published version of ackbar-mcp is read.
const DefaultPyPI = "https://pypi.org/pypi/ackbar-mcp/json"

// The room where the pub posts new versions.
const updatesRoom = "updates"

// Versions is what a pub serves at /versions.json, as far as Conan says it.
type Versions struct {
	Release int64  `json:"release,omitempty"` // Of the signed script, a time in seconds.
	MCP     string `json:"mcp"`               // The version of ackbar-mcp.
	Terms   string `json:"terms"`
}

// Live says where the versions that are live now are read.
type Live struct {
	Pub  string // The pub's address.
	PyPI string // DefaultPyPI, or empty to take the pub's word for ackbar-mcp.
}

// read returns what is live. ackbar-mcp is what can be installed, so the
// published package counts, not what the pub was built with.
func (l Live) read(ctx context.Context) (Versions, error) {
	var v Versions
	if err := readJSON(ctx, strings.TrimRight(l.Pub, "/")+"/versions.json", &v); err != nil {
		return v, fmt.Errorf("couldn't read what the pub has: %w", err)
	}
	if l.PyPI == "" {
		return v, nil
	}
	var p struct {
		Info struct {
			Version string `json:"version"`
		} `json:"info"`
	}
	if err := readJSON(ctx, l.PyPI, &p); err != nil || p.Info.Version == "" {
		return v, fmt.Errorf("couldn't read the published version of ackbar-mcp: %v", err)
	}
	v.MCP = p.Info.Version
	return v, nil
}

func readJSON(ctx context.Context, url string, into any) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("the address answered %s", res.Status)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(into)
}

// releasedAt says when the script was released.
func releasedAt(release int64) string {
	return time.Unix(release, 0).UTC().Format("2 Jan 2006 15:04") + " UTC"
}

// latestLine answers "what's the latest version?".
func latestLine(v Versions) string {
	line := "Latest: ackbar-mcp " + v.MCP
	if v.Release > 0 {
		line += ", and the script released " + releasedAt(v.Release)
	}
	return line + ". Terms " + v.Terms + "."
}
