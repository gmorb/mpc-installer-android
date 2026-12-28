package main

import (
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

//go:embed web/index.html
var indexHTML []byte

// App is the local web server. It listens on 127.0.0.1 only and every request must carry the random token the app printed, so
// nothing else on the network, and no web page open in the browser, can drive it. Nothing about the device is written to disk.
type App struct {
	cfg        Config
	token      string
	hosts      map[string]bool // accepted Host headers
	catalogURL string
	patchesURL string
	work       string

	mu      sync.Mutex
	dev     *Device
	uploads map[string]*Package
	cat     []CatPlugin
	catAt   time.Time
	catTag  string     // the catalog's ETag, to ask only for a newer one
	catMu   sync.Mutex // held while it is fetched
	job     *Job
	sig     signalsCache         // community counts (signals.go)
	moved   map[string]DevPlugin // old Synths folders the last move put into VST2 Plugins: only these may be deleted by the cleanup

	patches   []Patch
	patchesAt time.Time
	patchNote string            // why there are no patches (none published yet), shown by the page
	patchCode map[string][]byte // verified scripts by sha256, so connecting again does not download them again
}

func NewApp(cfg Config, token, hostport, catalogURL, work string) *App {
	port := hostport[strings.LastIndex(hostport, ":")+1:]
	return &App{cfg: cfg, token: token, catalogURL: catalogURL, patchesURL: patchesURLFor(catalogURL), work: work, uploads: map[string]*Package{}, patchCode: map[string][]byte{},
		hosts: map[string]bool{"127.0.0.1:" + port: true, "localhost:" + port: true}}
}

func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", a.index)
	mux.HandleFunc("/api/state", a.state)
	mux.HandleFunc("/api/connect", a.connect)
	mux.HandleFunc("/api/disconnect", a.disconnect)
	mux.HandleFunc("/api/catalog", a.catalog)
	mux.HandleFunc("/api/upload", a.upload)
	mux.HandleFunc("/api/discard", a.discard)
	mux.HandleFunc("/api/plan", a.plan)
	mux.HandleFunc("/api/install", a.install)
	mux.HandleFunc("/api/device", a.devicePlugins)
	mux.HandleFunc("/api/remove", a.remove)
	mux.HandleFunc("/api/mkroot", a.mkroot)
	mux.HandleFunc("/api/mkvst2", a.mkvst2)
	mux.HandleFunc("/api/remember", a.remember)
	mux.HandleFunc("/api/signals", a.signals)
	mux.HandleFunc("/api/discover", a.discover)
	mux.HandleFunc("/api/migrate", a.migrate)
	mux.HandleFunc("/api/migrate/cleanup", a.migrateCleanup)
	mux.HandleFunc("/api/migrate/delete", a.migrateDelete)
	mux.HandleFunc("/api/unregistered", a.unregistered)
	mux.HandleFunc("/api/register", a.register)
	mux.HandleFunc("/api/backups", a.backups)
	mux.HandleFunc("/api/prune", a.prune)
	mux.HandleFunc("/api/job", a.jobStatus)
	mux.HandleFunc("/api/patches", a.patchList)
	mux.HandleFunc("/api/patch/run", a.patchRun)
	return a.guard(mux)
}

func (a *App) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src https:; font-src data:; connect-src 'self'; form-action 'none'; base-uri 'none'; frame-ancestors 'none'")
		if !a.hosts[r.Host] { // a page reaching us through a rebound DNS name has another Host
			http.Error(w, "unexpected host", http.StatusForbidden)
			return
		}
		if o := r.Header.Get("Origin"); o != "" && !a.hosts[strings.TrimPrefix(o, "http://")] {
			http.Error(w, "unexpected origin", http.StatusForbidden)
			return
		}
		got := r.Header.Get("X-MPC-Token")
		if r.URL.Path == "/" {
			got = r.URL.Query().Get("t")
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(a.token)) != 1 {
			http.Error(w, "open the link the app printed (it contains the access token)", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// rescan reads the device again after a job. The scan can take a while (the connection may have to be made again after MPC
// restarted), and the page asks for the job's log all the time, so it runs without holding the lock.
func (a *App) rescan(dev *Device) {
	info, err := dev.scan(dev.Info.Host, dev.Info.Fingerprint)
	if err != nil {
		return
	}
	a.mu.Lock()
	dev.Info = info
	a.mu.Unlock()
}

// jobRunning: caller holds a.mu.
func (a *App) jobRunning() bool {
	if a.job == nil {
		return false
	}
	st, _, _, _ := a.job.snapshot(0)
	return st == "running"
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func postOnly(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		fail(w, http.StatusMethodNotAllowed, "POST only")
		return false
	}
	return true
}

func (a *App) index(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(indexHTML)
}

func (a *App) state(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	up := []*Package{}
	for _, p := range a.uploads {
		up = append(up, p)
	}
	sort.Slice(up, func(i, j int) bool { return up[i].Title+up[i].Handle < up[j].Title+up[j].Handle })
	out := map[string]any{"connected": a.dev != nil, "uploads": up}
	if a.dev != nil {
		out["device"] = a.dev.Info
		out["problems"] = a.dev.Info.problems()
		out["nativeProblems"] = a.dev.Info.nativeProblems()
	}
	if a.job != nil {
		out["job"] = a.job.ID
	}
	writeJSON(w, 200, out)
}

func (a *App) connect(w http.ResponseWriter, r *http.Request) {
	if !postOnly(w, r) {
		return
	}
	var in struct {
		Host, Password string
		Remember       *bool  // nil: leave what is saved alone; true: save these after connecting; false: forget
		Trust          string // the key the person accepted for this address after being told that it changed
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
		fail(w, 400, "bad request")
		return
	}
	a.mu.Lock()
	busy := a.jobRunning()
	a.mu.Unlock()
	if busy {
		fail(w, 409, "the app is still working on the MPC: wait for it to finish")
		return
	}
	known := in.Trust
	if rm, ok := loadRemembered(); ok && known == "" && rm.Host == strings.TrimSpace(in.Host) {
		known = rm.Key
	}
	dev, err := DialKnown(strings.TrimSpace(in.Host), in.Password, known, a.cfg)
	var kc *KeyChanged
	if errors.As(err, &kc) {
		writeJSON(w, 409, map[string]any{"error": kc.Error(), "keyChanged": map[string]string{"host": kc.Host, "old": kc.Old, "new": kc.New}})
		return
	}
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	if in.Remember != nil { // only details that worked are saved
		if *in.Remember {
			saveRemembered(remembered{Host: strings.TrimSpace(in.Host), Password: in.Password, Key: dev.Info.Fingerprint})
		} else {
			forgetRemembered()
		}
	}
	a.mu.Lock()
	if a.jobRunning() { // started while this was connecting
		a.mu.Unlock()
		dev.Close()
		fail(w, 409, "the app is still working on the MPC: wait for it to finish")
		return
	}
	if a.dev != nil {
		a.dev.Close()
	}
	a.dev = dev
	a.mu.Unlock()
	writeJSON(w, 200, map[string]any{"device": dev.Info, "problems": dev.Info.problems(), "nativeProblems": dev.Info.nativeProblems()})
}

func (a *App) disconnect(w http.ResponseWriter, r *http.Request) {
	if !postOnly(w, r) {
		return
	}
	a.mu.Lock()
	if a.jobRunning() {
		a.mu.Unlock()
		fail(w, 409, "the app is still working on the MPC: wait for it to finish")
		return
	}
	if a.dev != nil {
		a.dev.Close()
		a.dev = nil
	}
	a.mu.Unlock()
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// freshCat makes sure the app has a catalog no older than maxAge. A copy it already has stays when the network is down.
func (a *App) freshCat(maxAge time.Duration) error {
	a.catMu.Lock() // one download at a time
	defer a.catMu.Unlock()
	a.mu.Lock()
	have, at, tag := a.cat != nil, a.catAt, a.catTag
	a.mu.Unlock()
	if have && time.Since(at) <= maxAge {
		return nil
	}
	cat, tag, err := FetchCatalogIf(a.catalogURL, tag)
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case err == errNotModified && have:
		a.catAt = time.Now()
	case err != nil && have: // offline for a moment: the list it has is better than none
	case err != nil:
		return err
	default:
		a.cat, a.catAt, a.catTag = cat, time.Now(), tag
	}
	return nil
}

func (a *App) catalog(w http.ResponseWriter, r *http.Request) {
	// ?fresh=1 is the Refresh button and the page's own check while it is open: at most once in 20 seconds, and nothing is
	// downloaded when the catalog has not changed (its ETag)
	maxAge := 10 * time.Minute
	if r.URL.Query().Get("fresh") != "" {
		maxAge = 20 * time.Second
	}
	if err := a.freshCat(maxAge); err != nil {
		fail(w, 502, "cannot read the catalog: "+err.Error()+" (you can still install zips you have already downloaded)")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	where := map[string]DevPlugin{} // plugin folder -> where it is (the internal drive wins)
	if a.dev != nil {
		for _, dp := range a.dev.Info.Plugins {
			if _, ok := where[dp.Folder]; !ok {
				where[dp.Folder] = dp
			}
		}
	}
	vwhere := map[string]VPlugin{} // plugin folder in a VST2 Plugins folder -> where (the first drive wins)
	if a.dev != nil {
		for _, vp := range a.dev.Info.VPlugins {
			if _, ok := vwhere[vp.Folder]; !ok {
				vwhere[vp.Folder] = vp
			}
			for _, c := range a.cat { // the catalog names a version's VST2 Plugins folder
				if c.VST2Folder != "" && c.VST2Folder == vp.Folder {
					if _, ok := vwhere[c.Skin]; !ok {
						vwhere[c.Skin] = vp
					}
				}
			}
			if vp.Name != "" { // a converted plugin's folder is named after what the plugin reports, which can differ from the package's
				for _, c := range a.cat {
					if c.Name == vp.Name {
						if _, ok := vwhere[c.Skin]; !ok {
							vwhere[c.Skin] = vp
						}
					}
				}
			}
		}
	}
	type row struct {
		CatPlugin
		Installed        bool   `json:"installed"`
		InstalledAt      string `json:"installedAt,omitempty"` // the place, when it is not the internal drive
		InstalledVersion string `json:"installedVersion,omitempty"`
		Update           bool   `json:"update"`
	}
	rows := []row{}
	for _, c := range a.cat {
		if c.Kind == "addin" { // an addin is found by its id in the addins folder, and its folder records the version
			iv, ok := "", false
			if a.dev != nil {
				for _, da := range a.dev.Info.Addins {
					if da.ID == c.ID {
						iv, ok = da.Version, true
					}
				}
			}
			rows = append(rows, row{c, ok, "", iv, iv != "" && iv != c.Version})
			continue
		}
		dp, ok := where[c.Skin]
		iv, at := "", ""
		if vp, vok := vwhere[c.Skin]; vok && (!ok || a.dev.Info.Native) { // in a VST2 Plugins folder: its plugin.json has the version
			rows = append(rows, row{c, true, vdriveLabel(vp.Drive), vp.Version, vp.Version != "" && vp.Version != c.Version})
			continue
		}
		if ok {
			iv = a.dev.Info.Stores[dp.Root][c.ID]
			if rt, found := a.dev.Info.root(dp.Root); found && !rt.Primary {
				at = rt.Label
			}
		}
		rows = append(rows, row{c, ok, at, iv, iv != "" && iv != c.Version})
	}
	writeJSON(w, 200, map[string]any{"plugins": rows, "at": a.catAt.Unix()})
}

func (a *App) upload(w http.ResponseWriter, r *http.Request) {
	if !postOnly(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2*maxUncompressed)
	mr, err := r.MultipartReader()
	if err != nil {
		fail(w, 400, "expected a file upload")
		return
	}
	type res struct {
		Name    string   `json:"name"`
		Package *Package `json:"package,omitempty"`
		Error   string   `json:"error,omitempty"`
	}
	var out []res
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			fail(w, 400, err.Error())
			return
		}
		name := filepath.Base(part.FileName())
		if part.FileName() == "" {
			continue
		}
		handle := randHex(6)
		dest := filepath.Join(a.work, handle+".zip")
		f, err := os.Create(dest)
		if err != nil {
			fail(w, 500, err.Error())
			return
		}
		_, cerr := io.Copy(f, part)
		f.Close()
		if cerr != nil {
			os.Remove(dest)
			fail(w, 400, "upload failed: "+cerr.Error())
			return
		}
		p, perr := OpenPackage(dest, "upload")
		if perr != nil {
			os.Remove(dest)
			out = append(out, res{Name: name, Error: perr.Error()})
			continue
		}
		p.Handle = handle
		a.mu.Lock()
		a.uploads[handle] = p
		a.mu.Unlock()
		out = append(out, res{Name: name, Package: p})
	}
	writeJSON(w, 200, map[string]any{"results": out})
}

// mkroot creates a Synths folder on a drive under /media that has none (Device.MakeRoot), so plugins can be installed there.
func (a *App) mkroot(w http.ResponseWriter, r *http.Request) {
	if !postOnly(w, r) {
		return
	}
	var in struct{ Drive string }
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&in); err != nil {
		fail(w, 400, "bad request")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.dev == nil {
		fail(w, 400, "connect to the device first")
		return
	}
	if a.job != nil {
		if st, _, _, _ := a.job.snapshot(0); st == "running" {
			fail(w, 409, "an install is running: wait for it to finish")
			return
		}
	}
	if err := a.dev.MakeRoot(in.Drive); err != nil {
		fail(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"device": a.dev.Info, "problems": a.dev.Info.problems(), "nativeProblems": a.dev.Info.nativeProblems()})
}

// mkvst2 creates the VST2 Plugins folder on a drive that has none (Device.MakeVST2), for MPC OS 3.10.1+.
func (a *App) mkvst2(w http.ResponseWriter, r *http.Request) {
	if !postOnly(w, r) {
		return
	}
	var in struct{ Drive string }
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&in); err != nil {
		fail(w, 400, "bad request")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.dev == nil {
		fail(w, 400, "connect to the device first")
		return
	}
	if a.job != nil {
		if st, _, _, _ := a.job.snapshot(0); st == "running" {
			fail(w, 409, "an install is running: wait for it to finish")
			return
		}
	}
	if err := a.dev.MakeVST2(in.Drive); err != nil {
		fail(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"device": a.dev.Info, "problems": a.dev.Info.problems(), "nativeProblems": a.dev.Info.nativeProblems()})
}

// remember: GET says what "Remember this MPC" saved (to fill in the form), DELETE (or POST {"forget":true}) forgets it.
func (a *App) remember(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		rm, ok := loadRemembered()
		writeJSON(w, 200, map[string]any{"remember": ok, "host": rm.Host, "password": rm.Password})
		return
	}
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		fail(w, 405, "GET or POST")
		return
	}
	forgetRemembered()
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (a *App) discard(w http.ResponseWriter, r *http.Request) {
	if !postOnly(w, r) {
		return
	}
	var in struct{ Handle string }
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&in); err != nil {
		fail(w, 400, "bad request")
		return
	}
	a.mu.Lock()
	if p, ok := a.uploads[in.Handle]; ok {
		os.Remove(p.Path)
		delete(a.uploads, in.Handle)
	}
	a.mu.Unlock()
	writeJSON(w, 200, map[string]bool{"ok": true})
}

type selection struct {
	Catalog  []string `json:"catalog"`
	Uploads  []string `json:"uploads"`
	Root     string   `json:"root"`     // the Synths folder to install into ("" = the internal drive)
	Register bool     `json:"register"` // InstallOpts.Register
	Confirm  bool     `json:"confirm"`
	Method   string   `json:"method"`  // "vst2": into a drive's VST2 Plugins folder (MPC OS 3.10.1+); otherwise the Synths folder
	Drive    string   `json:"drive"`   // for "vst2": the drive (its mount point)
	Restart  bool     `json:"restart"` // for "vst2": restart MPC afterwards
}

// resolve turns a selection into install items. Caller holds a.mu.
func (a *App) resolve(s selection) ([]Item, error) {
	var items []Item
	seen := map[string]bool{}
	for _, id := range s.Catalog {
		if seen["c"+id] {
			continue
		}
		seen["c"+id] = true
		var found *CatPlugin
		for i := range a.cat {
			if a.cat[i].ID == id {
				c := a.cat[i]
				found = &c
			}
		}
		if found == nil {
			return nil, fmt.Errorf("%q is not in the catalog", id)
		}
		items = append(items, Item{Catalog: found})
	}
	for _, h := range s.Uploads {
		if seen["u"+h] {
			continue
		}
		seen["u"+h] = true
		p, ok := a.uploads[h]
		if !ok {
			return nil, errors.New("a zip you added is no longer there: add it again")
		}
		items = append(items, Item{Pkg: p})
	}
	if len(items) == 0 {
		return nil, errors.New("nothing selected")
	}
	return items, nil
}

func (a *App) plan(w http.ResponseWriter, r *http.Request) {
	if !postOnly(w, r) {
		return
	}
	var s selection
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&s); err != nil {
		fail(w, 400, "bad request")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	items, err := a.resolve(s)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	type line struct {
		Title   string `json:"title"`
		Version string `json:"version"`
		Source  string `json:"source"`
		MB      int64  `json:"mb"`
	}
	var lines []line
	restarts := 0
	if s.Method == "vst2" { // MPC keeps running: plugins in VST2 Plugins need no restart (one, at the end, only when asked for)
		for _, it := range items {
			if it.Catalog != nil {
				lines = append(lines, line{it.Catalog.Name, it.Catalog.Version, "catalog", it.Catalog.Size >> 20})
			} else {
				lines = append(lines, line{it.Pkg.Title, it.Pkg.Version, "your zip", it.Pkg.Size >> 20})
			}
		}
		if s.Restart {
			restarts = 1
		}
		writeJSON(w, 200, map[string]any{"items": lines, "restarts": restarts, "maybeMore": false})
		return
	}
	anyDefer, fromCatalog := false, false
	for _, it := range items {
		if it.Catalog != nil {
			lines = append(lines, line{it.Catalog.Name, it.Catalog.Version, "catalog", it.Catalog.Size >> 20})
			switch {
			case it.Catalog.Defer == nil:
				anyDefer, fromCatalog = true, true // an older catalog does not say: only known once the zip is downloaded
			case *it.Catalog.Defer:
				anyDefer = true
			default:
				restarts++ // its installer restarts MPC by itself
			}
		} else {
			lines = append(lines, line{it.Pkg.Title, it.Pkg.Version, "your zip", it.Pkg.Size >> 20})
			if it.Pkg.Defer {
				anyDefer = true
			} else {
				restarts++
			}
		}
	}
	if anyDefer {
		restarts++
	}
	writeJSON(w, 200, map[string]any{"items": lines, "restarts": restarts, "maybeMore": fromCatalog})
}

func (a *App) install(w http.ResponseWriter, r *http.Request) {
	if !postOnly(w, r) {
		return
	}
	var s selection
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&s); err != nil {
		fail(w, 400, "bad request")
		return
	}
	if !s.Confirm {
		fail(w, 400, "the install must be confirmed")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.dev == nil {
		fail(w, 400, "connect to the device first")
		return
	}
	if a.job != nil {
		if st, _, _, _ := a.job.snapshot(0); st == "running" {
			fail(w, 409, "an install is already running")
			return
		}
	}
	items, err := a.resolve(s)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	onOK := func(p *Package) { // an uploaded zip that installed is done with: drop it (one that failed stays, to try again)
		if p.Source != "upload" {
			return
		}
		a.mu.Lock()
		if _, ok := a.uploads[p.Handle]; ok {
			os.Remove(p.Path)
			delete(a.uploads, p.Handle)
		}
		a.mu.Unlock()
	}
	refresh := func(dev *Device) func() { return func() { a.rescan(dev) } }
	if s.Method == "vst2" {
		if s.Drive == "" {
			fail(w, 400, "choose where to install first (step 3, Install to)")
			return
		}
		drive, ok := a.dev.Info.vdrive(s.Drive)
		if !ok {
			fail(w, 400, "that is not a drive on the device (connect again to rescan)")
			return
		}
		if !drive.HasFolder {
			fail(w, 400, drive.Label+" has no "+VST2Dir+" folder yet: create it first")
			return
		}
		j := &Job{ID: randHex(4), State: "running"}
		a.job = j
		go RunNativeInstall(a.dev, drive, items, a.work, j, refresh(a.dev), InstallOpts{Restart: s.Restart, OnOK: onOK})
		writeJSON(w, 200, map[string]string{"job": j.ID})
		return
	}
	if s.Root == "" { // no silent default: the internal drive is only used when the page names it (after its warning)
		fail(w, 400, "choose where to install first (step 3, Install to)")
		return
	}
	root, ok := a.dev.Info.root(s.Root)
	if !ok {
		fail(w, 400, "that is not a plugin location on the device")
		return
	}
	j := &Job{ID: randHex(4), State: "running"}
	a.job = j
	dev := a.dev
	go RunInstall(dev, root, items, a.work, j, refresh(dev), InstallOpts{Register: s.Register, OnOK: onOK})
	writeJSON(w, 200, map[string]string{"job": j.ID})
}

func (a *App) jobStatus(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	j := a.job
	a.mu.Unlock()
	if j == nil {
		fail(w, 404, "no install has been started")
		return
	}
	since := 0
	fmt.Sscanf(r.URL.Query().Get("since"), "%d", &since)
	st, lines, next, result := j.snapshot(since)
	writeJSON(w, 200, map[string]any{"id": j.ID, "state": st, "lines": lines, "next": next, "result": result, "ok": j.okList(), "notes": j.noteList()})
}

// knownPlugin says what the app can tell about a plugin folder on the device: which files are the user's own is only known for
// plugins from the catalog and for zips dropped into this session, so those are the ones it will remove.
type knownPlugin struct {
	DevPlugin
	ID        string   `json:"id"`
	Version   string   `json:"version,omitempty"`
	RootLabel string   `json:"rootLabel"`
	Known     bool     `json:"known"`
	Keep      []string `json:"keep"`
	Source    string   `json:"source,omitempty"`
	Addin     bool     `json:"addin"`
}

// classify matches the device's plugin folders to the catalog and to the dropped zips. Caller holds a.mu and a.dev != nil.
func (a *App) classify() []knownPlugin {
	out := []knownPlugin{}
	for _, dp := range a.dev.Info.Plugins {
		kp := knownPlugin{DevPlugin: dp, Keep: []string{}}
		for _, c := range a.cat {
			if c.Skin == dp.Folder {
				kp.ID, kp.Known, kp.Source = c.ID, true, "catalog"
				if c.UserData != nil {
					kp.Keep = c.UserData
				}
			}
		}
		if !kp.Known {
			for _, p := range a.uploads {
				for _, m := range p.Plugins {
					if m.Skin == dp.Folder {
						kp.ID, kp.Known, kp.Source = m.ID, true, "your zip"
						if m.UserData != nil {
							kp.Keep = m.UserData
						}
					}
				}
			}
		}
		kp.Version = a.dev.Info.Stores[dp.Root][kp.ID]
		if rt, ok := a.dev.Info.root(dp.Root); ok {
			kp.RootLabel = rt.Label
		}
		out = append(out, kp)
	}
	for _, da := range a.dev.Info.Addins { // listed after the plugins, as one more location; removable when it carries its uninstall.sh
		out = append(out, knownPlugin{DevPlugin: DevPlugin{Root: a.dev.cfg.AddinsDir, Folder: da.ID, Name: da.Name}, ID: da.ID,
			Version: da.Version, RootLabel: "Addins", Known: da.Removable, Keep: []string{}, Source: "addin", Addin: true})
	}
	return out
}

// ensureCat loads the catalog if it is not loaded yet, so plugins from it can be recognised; an offline catalog is not an error here.
func (a *App) ensureCat() {
	a.freshCat(10 * time.Minute)
}

func (a *App) devicePlugins(w http.ResponseWriter, r *http.Request) {
	a.ensureCat()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.dev == nil {
		fail(w, 400, "connect to the device first")
		return
	}
	type vrow struct {
		VPlugin
		DriveLabel string `json:"driveLabel"`
	}
	vps := []vrow{}
	for _, vp := range a.dev.Info.VPlugins {
		vps = append(vps, vrow{vp, vdriveLabel(vp.Drive)})
	}
	writeJSON(w, 200, map[string]any{"plugins": a.classify(), "roots": a.dev.Info.Roots, "vplugins": vps})
}

func (a *App) remove(w http.ResponseWriter, r *http.Request) {
	if !postOnly(w, r) {
		return
	}
	var in struct {
		Items []struct {
			Root   string `json:"root"`
			Folder string `json:"folder"`
			Native bool   `json:"native"` // a folder in a VST2 Plugins folder; Root is then the drive
		} `json:"items"`
		Confirm bool `json:"confirm"`
		Restart bool `json:"restart"` // VST2 Plugins folders: restart MPC afterwards (the Synths way always restarts it)
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
		fail(w, 400, "bad request")
		return
	}
	if !in.Confirm {
		fail(w, 400, "the removal must be confirmed")
		return
	}
	a.ensureCat()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.dev == nil {
		fail(w, 400, "connect to the device first")
		return
	}
	if a.job != nil {
		if st, _, _, _ := a.job.snapshot(0); st == "running" {
			fail(w, 409, "a job is already running")
			return
		}
	}
	var natives []VPlugin
	for _, it := range in.Items { // VST2 Plugins folders: checked against what the last scan found there, never taken from the page
		if !it.Native {
			continue
		}
		found := false
		for _, vp := range a.dev.Info.VPlugins {
			if vp.Drive == it.Root && vp.Folder == it.Folder {
				natives, found = append(natives, vp), true
				break
			}
		}
		if !found {
			fail(w, 400, fmt.Sprintf("%q is not a plugin folder in a %s folder on the device", it.Folder, VST2Dir))
			return
		}
	}
	if len(natives) > 0 {
		if len(natives) != len(in.Items) {
			fail(w, 400, "remove plugins from the "+VST2Dir+" folder and from Synths folders separately")
			return
		}
		j := &Job{ID: randHex(4), State: "running"}
		a.job = j
		dev := a.dev
		go RunNativeRemove(dev, natives, j, func() { a.rescan(dev) }, in.Restart)
		writeJSON(w, 200, map[string]string{"job": j.ID})
		return
	}
	byKey := map[string]knownPlugin{}
	for _, kp := range a.classify() {
		byKey[kp.Root+"\x00"+kp.Folder] = kp
	}
	var plans []RemovePlan
	seen := map[string]bool{}
	for _, it := range in.Items { // the plan is rebuilt here from what the device and the catalog say, never from the page
		key := it.Root + "\x00" + it.Folder
		if seen[key] {
			continue
		}
		seen[key] = true
		kp, ok := byKey[key]
		if !ok {
			fail(w, 400, fmt.Sprintf("%q is not a plugin folder on the device", it.Folder))
			return
		}
		if kp.Addin && !kp.Known {
			fail(w, 400, fmt.Sprintf("the addin %s has no uninstall.sh in its folder (it was not installed by the addin installer): remove it by hand", it.Folder))
			return
		}
		if !kp.Known {
			fail(w, 400, fmt.Sprintf("%s was not installed from the catalog, so the app cannot tell which files in it are yours. Drop its release zip above to manage it, or remove it by hand.", it.Folder))
			return
		}
		plans = append(plans, RemovePlan{Root: kp.Root, Folder: kp.Folder, UID: kp.UID, ID: kp.ID, Keep: kp.Keep, Addin: kp.Addin})
	}
	if len(plans) == 0 {
		fail(w, 400, "nothing selected")
		return
	}
	j := &Job{ID: randHex(4), State: "running"}
	a.job = j
	dev := a.dev
	go RunRemove(dev, plans, j, func() {
		a.rescan(dev)
	})
	writeJSON(w, 200, map[string]string{"job": j.ID})
}

// unregistered says which plugin folders MPC does not know yet (what registering would add), without changing anything.
func (a *App) unregistered(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	dev := a.dev
	a.mu.Unlock()
	if dev == nil {
		fail(w, 400, "connect to the device first")
		return
	}
	plan, err := dev.SyncPlan()
	if err != nil {
		fail(w, 502, err.Error())
		return
	}
	labels := map[string]string{}
	for _, rt := range dev.Info.Roots {
		labels[rt.Path] = rt.Label
	}
	type item struct {
		SyncItem
		RootLabel string `json:"rootLabel"`
	}
	add := []item{}
	for _, it := range plan.Add {
		add = append(add, item{it, labels[it.Root]})
	}
	writeJSON(w, 200, map[string]any{"add": add, "remove": plan.Remove, "skipped": plan.Skipped})
}

func (a *App) register(w http.ResponseWriter, r *http.Request) {
	if !postOnly(w, r) {
		return
	}
	var in struct {
		Confirm bool `json:"confirm"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&in); err != nil || !in.Confirm {
		fail(w, 400, "registering must be confirmed")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.dev == nil {
		fail(w, 400, "connect to the device first")
		return
	}
	if a.job != nil {
		if st, _, _, _ := a.job.snapshot(0); st == "running" {
			fail(w, 409, "a job is already running")
			return
		}
	}
	j := &Job{ID: randHex(4), State: "running"}
	a.job = j
	dev := a.dev
	go RunRegister(dev, j, func() {
		a.rescan(dev)
	})
	writeJSON(w, 200, map[string]string{"job": j.ID})
}

func (a *App) backups(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	dev := a.dev
	a.mu.Unlock()
	if dev == nil {
		fail(w, 400, "connect to the device first")
		return
	}
	bi, err := dev.Backups()
	if err != nil {
		fail(w, 502, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"backups": bi, "keepDefault": 10, "keepMin": minKeep, "keepMax": maxKeep})
}

func (a *App) prune(w http.ResponseWriter, r *http.Request) {
	if !postOnly(w, r) {
		return
	}
	var in struct {
		Keep    int  `json:"keep"`
		Confirm bool `json:"confirm"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&in); err != nil {
		fail(w, 400, "bad request")
		return
	}
	if !in.Confirm {
		fail(w, 400, "the cleanup must be confirmed")
		return
	}
	if in.Keep < minKeep || in.Keep > maxKeep {
		fail(w, 400, fmt.Sprintf("keep between %d and %d backups: the newest one is never deleted", minKeep, maxKeep))
		return
	}
	a.mu.Lock()
	dev := a.dev
	busy := false
	if a.job != nil {
		if st, _, _, _ := a.job.snapshot(0); st == "running" {
			busy = true
		}
	}
	a.mu.Unlock()
	if dev == nil {
		fail(w, 400, "connect to the device first")
		return
	}
	if busy {
		fail(w, 409, "an install or removal is running: wait for it to finish")
		return
	}
	n, err := dev.PruneBackups(in.Keep, nil)
	if err != nil {
		fail(w, 502, err.Error())
		return
	}
	bi, _ := dev.Backups()
	writeJSON(w, 200, map[string]any{"deleted": n, "backups": bi})
}

// patchList is read only: the manifest (cached ten minutes) and, when connected, each patch's state from its script's `status`.
// Nothing is applied here; while a job runs the device is not asked at all.
func (a *App) patchList(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	if a.patches == nil || time.Since(a.patchesAt) > 10*time.Minute {
		a.mu.Unlock()
		ps, err := FetchPatches(a.patchesURL)
		a.mu.Lock()
		switch {
		case errors.Is(err, errNoPatches):
			a.patches, a.patchesAt, a.patchNote = []Patch{}, time.Now(), "No device patches are published yet."
		case err != nil:
			a.mu.Unlock()
			fail(w, 502, "cannot read the patch list: "+err.Error())
			return
		default:
			a.patches, a.patchesAt, a.patchNote = ps, time.Now(), ""
		}
	}
	patches, note, dev := a.patches, a.patchNote, a.dev
	if a.job != nil {
		if st, _, _, _ := a.job.snapshot(0); st == "running" {
			dev, note = nil, "A job is running: patch states are checked when it is done."
		}
	}
	a.mu.Unlock()
	fetch := a.patchScript
	writeJSON(w, 200, map[string]any{"patches": PatchRows(dev, patches, fetch), "note": note, "connected": dev != nil})
}

// patchScript returns a patch's script, downloaded once and checked against the manifest's sha256 (never an unverified copy).
func (a *App) patchScript(p Patch) ([]byte, error) {
	a.mu.Lock()
	data, ok := a.patchCode[p.Script.SHA256]
	a.mu.Unlock()
	if ok {
		return data, nil
	}
	data, err := FetchPatchScript(p)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.patchCode[p.Script.SHA256] = data
	a.mu.Unlock()
	return data, nil
}

// patchRun applies or undoes one patch from the published manifest. The patch is found by id in the manifest the app fetched, never
// described by the page; the user must have typed the confirmation word for that action; one job at a time. Progress is the job log.
func (a *App) patchRun(w http.ResponseWriter, r *http.Request) {
	if !postOnly(w, r) {
		return
	}
	var in struct {
		ID      string `json:"id"`
		Action  string `json:"action"`
		Confirm string `json:"confirm"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&in); err != nil {
		fail(w, 400, "bad request")
		return
	}
	word := map[string]string{"install": ConfirmApply, "uninstall": ConfirmUndo}[in.Action]
	if word == "" {
		fail(w, 400, "unknown action")
		return
	}
	if in.Confirm != word {
		fail(w, 400, "type "+word+" to confirm")
		return
	}
	busy := func() bool {
		if a.job != nil {
			st, _, _, _ := a.job.snapshot(0)
			return st == "running"
		}
		return false
	}
	a.mu.Lock()
	var p *Patch
	for i := range a.patches {
		if a.patches[i].ID == in.ID {
			p = &a.patches[i]
		}
	}
	dev := a.dev
	switch {
	case dev == nil:
		a.mu.Unlock()
		fail(w, 400, "connect to the device first")
		return
	case p == nil:
		a.mu.Unlock()
		fail(w, 404, "that patch is not in the list (open the Advanced step first)")
		return
	case busy():
		a.mu.Unlock()
		fail(w, 409, "a job is already running")
		return
	}
	patch := *p
	a.mu.Unlock()
	if dev.Info.Arch != "" && patch.Supports.Arch != dev.Info.Arch {
		fail(w, 400, "this patch is built for "+patch.Supports.Arch+"; this device is "+dev.Info.Arch)
		return
	}
	if in.Action == "uninstall" && !patch.Reversible {
		fail(w, 400, "this patch cannot be undone from the app")
		return
	}
	script, err := a.patchScript(patch)
	if err != nil {
		fail(w, 502, err.Error())
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.dev != dev {
		fail(w, 409, "the device changed; try again")
		return
	}
	if busy() { // the lock was released while the script was fetched
		fail(w, 409, "a job is already running")
		return
	}
	j := &Job{ID: randHex(4), State: "running"}
	a.job = j
	go RunPatch(dev, patch, script, in.Action, j, func() {
		a.rescan(dev)
	})
	writeJSON(w, 200, map[string]string{"job": j.ID})
}

type folderRef struct {
	Root   string `json:"root"`
	Folder string `json:"folder"`
}

// migrate moves plugins from Synths folders into a drive's VST2 Plugins folder (RunMigrate), for MPC OS 3.10.1+.
func (a *App) migrate(w http.ResponseWriter, r *http.Request) {
	if !postOnly(w, r) {
		return
	}
	var in struct {
		Items   []folderRef `json:"items"`
		Drive   string      `json:"drive"`
		Confirm bool        `json:"confirm"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
		fail(w, 400, "bad request")
		return
	}
	if !in.Confirm {
		fail(w, 400, "moving must be confirmed")
		return
	}
	a.ensureCat()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.dev == nil {
		fail(w, 400, "connect to the device first")
		return
	}
	if a.job != nil {
		if st, _, _, _ := a.job.snapshot(0); st == "running" {
			fail(w, 409, "a job is already running")
			return
		}
	}
	drive, ok := a.dev.Info.vdrive(in.Drive)
	if !ok || !drive.HasFolder {
		fail(w, 400, "choose a drive with a "+VST2Dir+" folder first (step 3, Install to)")
		return
	}
	byKey := map[string]knownPlugin{}
	for _, kp := range a.classify() {
		if !kp.Addin {
			byKey[kp.Root+"\x00"+kp.Folder] = kp
		}
	}
	var items []MoveItem
	seen := map[string]bool{}
	for _, it := range in.Items { // only folders the last scan found in a Synths folder
		k := it.Root + "\x00" + it.Folder
		kp, ok := byKey[k]
		if !ok {
			fail(w, 400, fmt.Sprintf("%q is not a plugin folder in a Synths folder on the device", it.Folder))
			return
		}
		if !seen[k] {
			seen[k] = true
			items = append(items, MoveItem{DevPlugin: kp.DevPlugin, Version: kp.Version})
		}
	}
	if len(items) == 0 {
		fail(w, 400, "nothing selected")
		return
	}
	j := &Job{ID: randHex(4), State: "running"}
	a.job = j
	dev := a.dev
	a.moved = map[string]DevPlugin{}
	go RunMigrate(dev, drive, items, j, func() {
		a.mu.Lock()
		for _, k := range j.okList() {
			for _, it := range items {
				if moveKey(it.Root, it.Folder) == k {
					a.moved[it.Root+"\x00"+it.Folder] = it.DevPlugin
				}
			}
		}
		a.mu.Unlock()
		a.rescan(dev)
	})
	writeJSON(w, 200, map[string]string{"job": j.ID})
}

// migrateCleanup deletes old Synths copies of plugins the last move put into VST2 Plugins (RunMigrateCleanup); nothing else.
func (a *App) migrateCleanup(w http.ResponseWriter, r *http.Request) {
	if !postOnly(w, r) {
		return
	}
	var in struct {
		Items   []folderRef `json:"items"`
		Confirm bool        `json:"confirm"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
		fail(w, 400, "bad request")
		return
	}
	if !in.Confirm {
		fail(w, 400, "deleting must be confirmed")
		return
	}
	a.ensureCat()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.dev == nil {
		fail(w, 400, "connect to the device first")
		return
	}
	if a.job != nil {
		if st, _, _, _ := a.job.snapshot(0); st == "running" {
			fail(w, 409, "a job is already running")
			return
		}
	}
	ids := map[string]string{}
	for _, kp := range a.classify() {
		ids[kp.Root+"\x00"+kp.Folder] = kp.ID
	}
	var plans []RemovePlan
	for _, it := range in.Items {
		k := it.Root + "\x00" + it.Folder
		dp, ok := a.moved[k]
		if !ok {
			fail(w, 400, fmt.Sprintf("%s was not moved to %s in this session, so its old copy is not deleted from here", it.Folder, VST2Dir))
			return
		}
		plans = append(plans, RemovePlan{Root: dp.Root, Folder: dp.Folder, UID: dp.UID, ID: ids[k]})
	}
	if len(plans) == 0 {
		fail(w, 400, "nothing selected")
		return
	}
	j := &Job{ID: randHex(4), State: "running"}
	a.job = j
	dev := a.dev
	go RunMigrateCleanup(dev, plans, j, func() {
		a.mu.Lock()
		for _, p := range plans {
			delete(a.moved, p.Root+"\x00"+p.Folder)
		}
		a.mu.Unlock()
		a.rescan(dev)
	})
	writeJSON(w, 200, map[string]string{"job": j.ID})
}

// migrateDelete deletes old Synths plugins without moving them first (the person does not want them in VST2 Plugins): folder and
// entry in MPC's old plugin list, everything in the folder included. Only plugin folders the last scan found, never addins.
func (a *App) migrateDelete(w http.ResponseWriter, r *http.Request) {
	if !postOnly(w, r) {
		return
	}
	var in struct {
		Items   []folderRef `json:"items"`
		Confirm bool        `json:"confirm"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
		fail(w, 400, "bad request")
		return
	}
	if !in.Confirm {
		fail(w, 400, "deleting must be confirmed")
		return
	}
	a.ensureCat()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.dev == nil {
		fail(w, 400, "connect to the device first")
		return
	}
	if a.job != nil {
		if st, _, _, _ := a.job.snapshot(0); st == "running" {
			fail(w, 409, "a job is already running")
			return
		}
	}
	byKey := map[string]knownPlugin{}
	for _, kp := range a.classify() {
		if !kp.Addin {
			byKey[kp.Root+"\x00"+kp.Folder] = kp
		}
	}
	var plans []RemovePlan
	for _, it := range in.Items {
		kp, ok := byKey[it.Root+"\x00"+it.Folder]
		if !ok {
			fail(w, 400, fmt.Sprintf("%q is not a plugin folder in a Synths folder on the device", it.Folder))
			return
		}
		plans = append(plans, RemovePlan{Root: kp.Root, Folder: kp.Folder, UID: kp.UID, ID: kp.ID})
	}
	if len(plans) == 0 {
		fail(w, 400, "nothing selected")
		return
	}
	j := &Job{ID: randHex(4), State: "running"}
	a.job = j
	dev := a.dev
	go RunMigrateCleanup(dev, plans, j, func() {
		a.rescan(dev)
	})
	writeJSON(w, 200, map[string]string{"job": j.ID})
}
