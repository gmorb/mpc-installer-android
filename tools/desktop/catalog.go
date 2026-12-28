package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The catalog moved with the project to the open-mpc organisation; the old address is tried when the new one cannot be reached.
const defaultCatalogURL = "https://open-mpc.github.io/catalog.json"

var fallbackCatalogURLs = map[string]string{defaultCatalogURL: "https://sd88me.github.io/mpc-vst-plugins/catalog.json"}

// deviceNames are the catalog's device ids (registry "devices") as people know them.
var deviceNames = map[string]string{"mpc-sample": "MPC Sample"}

// Asset is one downloadable zip of a version: the Gen2 (aarch64) build sits beside the main (armv7) one.
type Asset struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	URL    string `json:"url"`
}

// CatPlugin is what the app offers from the catalog: the newest stable, non-yanked version of every downloadable plugin.
type CatPlugin struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Author      string   `json:"author"`
	Kind        string   `json:"kind"`
	Role        string   `json:"role,omitempty"` // "midi": a MIDI generator or sequencer (listed under its own tab)
	Summary     string   `json:"summary"`
	Version     string   `json:"version"`
	Size        int64    `json:"size"`
	SHA256      string   `json:"sha256"`
	URL         string   `json:"url"`
	Skin        string   `json:"skin"`
	ParamCompat int      `json:"param_compat"`
	UID         string   `json:"uid"`
	UserData    []string `json:"user_data"`
	Defer       *bool    `json:"defer"`         // true: the installer understands -n (one MPC restart for a batch); false: it restarts MPC itself; null: the catalog does not say
	OSCompat    []string `json:"os_compat"`     // the MPC OS generations it works on ("2.x", "3.x"); empty when the catalog does not say
	OSWhy       []string `json:"os_compat_why"` // why it is not 2.x, when it is not
	MaxGlibc    string   `json:"max_glibc"`     // the newest glibc its library needs; empty when the catalog does not say
	Tested2x    bool     `json:"tested_2x"`     // the version has a tested.json entry on MPC OS 2.x firmware
	Gen2        bool     `json:"gen2"`          // the version also has a Gen2 (aarch64) zip; SHA256/URL/Size above are the Gen1 (armv7) one
	Aarch64     *Asset   `json:"aarch64,omitempty"`
	Gen2Only    bool     `json:"gen2_only"`             // no armv7 zip at all: SHA256/URL/Size above are the aarch64 one
	Screenshot  string   `json:"screenshot,omitempty"`  // https picture for the list (1280×628, shown at 2:1); empty when there is none
	Devices     []string `json:"devices,omitempty"`     // the only devices it is for ("mpc-sample"); empty: every MPC and Force
	VerifiedOn  []string `json:"verified_on"`           // device groups it has a tested.json entry for: "gen1", "gen2", "sample"
	VST2Folder  string   `json:"vst2_folder,omitempty"` // its folder name in a VST2 Plugins folder (MPC OS 3.10.1+), from the catalog
	Downloads   int      `json:"downloads"`             // all versions, from GitHub's release counts
	Tier        string   `json:"tier"`                  // "verified", "listed" or "experimental"
	Featured    bool     `json:"featured"`
	Repo        string   `json:"repo,omitempty"` // owner/name on GitHub
	License     string   `json:"license,omitempty"`
	MinOS       string   `json:"min_os,omitempty"`    // the oldest MPC OS its author supports ("3.10.1"); on a Sample-only plugin, MPC Sample firmware ("1.4")
	Depends     []Dep    `json:"depends,omitempty"`   // other catalog plugins it needs
	Conflicts   []string `json:"conflicts,omitempty"` // catalog ids it must not be installed beside
	Added       string   `json:"added,omitempty"`     // the day it joined the catalog, "2026-12-27"
	Updated     string   `json:"updated,omitempty"`   // the day of its newest release
	Requires    string   `json:"requires,omitempty"`  // one line: ROMs, a network connection and the like
}

// Dep is a catalog plugin another one needs, with the version rules that must hold ([[">=", "1.2.0"]]).
type Dep struct {
	ID    string      `json:"id"`
	Rules [][2]string `json:"rules,omitempty"`
}

// For returns the plugin with the zip that fits the connected device, or an error that says why it cannot go on it.
func (c CatPlugin) For(i DeviceInfo) (CatPlugin, error) {
	if c.MinOS != "" {
		have := i.MPCVersion
		if have == "" {
			have = i.Firmware
		}
		var min []int
		for _, p := range strings.Split(c.MinOS, ".") {
			n, err := strconv.Atoi(p)
			if err != nil {
				min = nil
				break
			}
			min = append(min, n)
		}
		onSample, forSample := i.Device == "mpc-sample", len(c.Devices) == 1 && c.Devices[0] == "mpc-sample" // each numbers its firmware its own way
		if have != "" && len(min) > 0 && onSample == forSample && !versionAtLeast(have, min) {
			return c, fmt.Errorf("%s needs %s %s or later, and this device has %s: update it first", c.Name, map[bool]string{true: "MPC Sample firmware", false: "MPC OS"}[forSample], c.MinOS, have)
		}
	}
	return c.ForDevice(i.Arch, i.Device)
}

// ForDevice is ForArch for a device that is device ("mpc-sample" for the MPC Sample, "" for any other MPC), after refusing a
// plugin limited to other devices: an addin made for the Sample's screen does nothing on a Live III.
func (c CatPlugin) ForDevice(arch, device string) (CatPlugin, error) {
	if len(c.Devices) > 0 {
		ok := false
		var names []string
		for _, d := range c.Devices {
			ok = ok || d == device
			if n := deviceNames[d]; n != "" {
				d = n
			}
			names = append(names, d)
		}
		if !ok {
			return c, fmt.Errorf("%s %s is only for the %s", c.Name, c.Version, strings.Join(names, " and "))
		}
	}
	return c.ForArch(arch)
}

// ForArch returns the plugin with the zip that fits a device whose `uname -m` is arch: the armv7 zip on Gen1 and Force, the aarch64
// zip on Gen2 (an error when the version has none, so a Gen2 device never gets a library it cannot load).
func (c CatPlugin) ForArch(arch string) (CatPlugin, error) {
	if arch != "aarch64" {
		if c.Gen2Only {
			return c, fmt.Errorf("%s %s is only built for 64-bit MPCs (aarch64): there is no build for this one", c.Name, c.Version)
		}
		return c, nil
	}
	if c.Aarch64 == nil {
		return c, fmt.Errorf("%s %s has no Gen2 (aarch64) build yet", c.Name, c.Version)
	}
	c.Size, c.SHA256, c.URL = c.Aarch64.Size, c.Aarch64.SHA256, c.Aarch64.URL
	return c, nil
}

type rawCatalog struct {
	Schema  int `json:"schema"`
	Plugins []struct {
		ID           string   `json:"id"`
		Name         string   `json:"name"`
		Author       string   `json:"author"`
		Kind         string   `json:"kind"`
		Role         string   `json:"role"`
		Summary      string   `json:"summary"`
		Distribution string   `json:"distribution"`
		Screenshot   string   `json:"screenshot"`
		Latest       string   `json:"latest"`
		Devices      []string `json:"devices"`
		VerifiedOn   []string `json:"verified_on"`
		Downloads    int      `json:"downloads"`
		Tier         string   `json:"tier"`
		Featured     bool     `json:"featured"`
		Repo         string   `json:"repo"`
		License      string   `json:"license"`
		MinOS        string   `json:"min_os"`
		Added        string   `json:"added"`
		Updated      string   `json:"updated"`
		Versions     []struct {
			Version  string           `json:"version"`
			Size     int64            `json:"size"`
			SHA256   string           `json:"sha256"`
			URL      string           `json:"url"`
			Channel  string           `json:"channel"`
			Yanked   bool             `json:"yanked"`
			Defer    *bool            `json:"defer"`
			OSCompat []string         `json:"os_compat"`
			OSWhy    []string         `json:"os_compat_why"`
			MaxGlibc string           `json:"max_glibc"`
			Assets   map[string]Asset `json:"assets"`
			Gen2Only bool             `json:"gen2_only"`
			VST2     *struct {
				Folder string `json:"folder"`
			} `json:"vst2"`
			ParamCompat int      `json:"param_compat"`
			Depends     []Dep    `json:"depends"`
			Conflicts   []string `json:"conflicts"`
			Requires    string   `json:"requires"`
			Manifest    struct {
				Skin     string   `json:"skin"`
				UID      string   `json:"uid"`
				UserData []string `json:"user_data"`
			} `json:"manifest"`
			Tested []struct {
				Firmware string `json:"firmware"`
			} `json:"tested"`
		} `json:"versions"`
	} `json:"plugins"`
}

func parseCatalog(data []byte) ([]CatPlugin, error) {
	var rc rawCatalog
	if err := json.Unmarshal(data, &rc); err != nil {
		return nil, err
	}
	if rc.Schema != 1 {
		return nil, fmt.Errorf("catalog schema %d is not supported by this app", rc.Schema)
	}
	var out []CatPlugin
	for _, p := range rc.Plugins {
		if p.Distribution != "release" || !idRe.MatchString(p.ID) {
			continue
		}
		for _, v := range p.Versions {
			if v.Yanked || v.Channel != "stable" || v.Version != p.Latest || !isHTTPS(v.URL) || len(v.SHA256) != 64 {
				continue
			}
			var a64 *Asset
			if a, ok := v.Assets["aarch64"]; ok && isHTTPS(a.URL) && len(a.SHA256) == 64 {
				a64 = &a
			}
			tested2x := false
			for _, t := range v.Tested {
				tested2x = tested2x || strings.HasPrefix(t.Firmware, "2.")
			}
			shot := ""
			if isHTTPS(p.Screenshot) {
				shot = p.Screenshot
			}
			vf := ""
			if v.VST2 != nil {
				vf = v.VST2.Folder
			}
			ver := p.VerifiedOn
			if ver == nil {
				ver = []string{}
			}
			out = append(out, CatPlugin{ID: p.ID, Name: p.Name, Author: p.Author, Kind: p.Kind, Role: p.Role, Summary: p.Summary, Version: v.Version, Screenshot: shot,
				Size: v.Size, SHA256: v.SHA256, URL: v.URL, Skin: v.Manifest.Skin, ParamCompat: v.ParamCompat, UID: v.Manifest.UID, UserData: v.Manifest.UserData, Defer: v.Defer,
				OSCompat: v.OSCompat, OSWhy: v.OSWhy, MaxGlibc: v.MaxGlibc, Tested2x: tested2x, Gen2: a64 != nil, Aarch64: a64, Gen2Only: v.Gen2Only,
				Devices: p.Devices, VerifiedOn: ver, VST2Folder: vf, Downloads: p.Downloads, Tier: p.Tier, Featured: p.Featured, Repo: repoOK(p.Repo), License: p.License,
				MinOS: p.MinOS, Depends: v.Depends, Conflicts: v.Conflicts, Added: p.Added, Updated: p.Updated, Requires: v.Requires})
			break
		}
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, nil
}

func isHTTPS(u string) bool {
	p, err := url.Parse(u)
	return err == nil && p.Scheme == "https" && p.Host != ""
}

// onlyHTTPS: a redirect from https to plain http would let anyone on the network answer in the server's place.
func onlyHTTPS(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" && via[0].URL.Scheme == "https" {
		return errors.New("redirected to an address that is not https")
	}
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	return nil
}

var httpClient = &http.Client{Timeout: 20 * time.Minute, CheckRedirect: onlyHTTPS}

// catalogClient reads the catalog: a few MB, so a connection that hangs is given up on.
var catalogClient = &http.Client{Timeout: 90 * time.Second, CheckRedirect: onlyHTTPS}

// maxCatalog is far above the catalog's size, which grows with every plugin (it lists every version of each).
const maxCatalog = 128 << 20

var errNotModified = errors.New("not modified")

func FetchCatalog(u string) ([]CatPlugin, error) {
	c, _, err := FetchCatalogIf(u, "")
	return c, err
}

// FetchCatalogIf reads the catalog, unless it is still the one etag names (errNotModified: nothing was downloaded). It returns the
// new etag.
func FetchCatalogIf(u, etag string) ([]CatPlugin, string, error) {
	c, tag, err := fetchCatalog(u, etag)
	if err != nil && err != errNotModified {
		if old, ok := fallbackCatalogURLs[u]; ok {
			if c2, _, err2 := fetchCatalog(old, ""); err2 == nil {
				return c2, "", nil
			}
		}
	}
	return c, tag, err
}

func fetchCatalog(u, etag string) ([]CatPlugin, string, error) {
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return nil, "", err
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := catalogClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified && etag != "" {
		return nil, etag, errNotModified
	}
	if resp.StatusCode != 200 {
		return nil, "", fmt.Errorf("catalog: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalog+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > maxCatalog {
		return nil, "", errors.New("it is larger than this version of the app can read: update the app")
	}
	c, err := parseCatalog(data)
	return c, resp.Header.Get("ETag"), err
}

// Download fetches a release zip over https into dest and checks it against the catalog's sha256 and size; a mismatch removes it.
func Download(c CatPlugin, dest string, progress func(done, total int64)) error {
	if !isHTTPS(c.URL) {
		return errors.New("the catalog gave a download link that is not https")
	}
	resp, err := httpClient.Get(c.URL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("download: HTTP %d", resp.StatusCode)
	}
	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	limit := c.Size + 1
	if c.Size <= 0 || c.Size > maxUncompressed {
		limit = maxUncompressed
	}
	var done int64
	buf := make([]byte, 256<<10)
	body := io.LimitReader(resp.Body, limit)
	for {
		n, rerr := body.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
			if _, werr := f.Write(buf[:n]); werr != nil {
				return werr
			}
			done += int64(n)
			if progress != nil {
				progress(done, c.Size)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	if c.Size > 0 && done != c.Size {
		os.Remove(dest)
		return fmt.Errorf("%s: downloaded %d bytes, the catalog says %d", c.Name, done, c.Size)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != c.SHA256 {
		os.Remove(dest)
		return fmt.Errorf("%s does not match its sha256 in the catalog: nothing was installed", c.Name)
	}
	return nil
}

var repoRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

func repoOK(r string) string {
	if repoRe.MatchString(r) && !strings.Contains(r, "..") {
		return r
	}
	return ""
}
