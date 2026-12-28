package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ownJSONPkg is a catalog release as made since November 2026: the plugin folder brings its own plugin.json, and the manifest says
// which folder holds the user's files.
func ownJSONPkg(t *testing.T) *Package {
	t.Helper()
	top, skin := "Acid-2.2.0", "Acme - VST - Acid"
	d := top + "/portable/" + skin + "/"
	p, err := OpenPackage(writeZip(t, t.TempDir(), []zent{
		{top + "/install.sh", 0o755, newInstall}, {top + "/uninstall.sh", 0o755, "#!/bin/sh\n"}, {top + "/SHA256SUMS", 0, ""}, {top + "/plugin_list.awk", 0, ""},
		{top + "/mpc-plugin.json", 0, manifest("acid", skin, "2.2.0", func(m *Manifest) { m.UserData = []string{"roms"} })},
		{d + "plugin-meta.xml", 0, `<?xml version="1.0"?><PLUGIN name="Acid" manufacturer="Acme" file="%payload-path%/` + skin + `/lib/acid.so" uid="41634964" isInstrument="1"/>`},
		{d + "mpc-plugin.json", 0, "{}"},
		{d + "plugin.json", 0, `{"name": "Acid", "manufacturer": "Acme", "version": "2.2.0", "format": "vst2", "uid": "0x41634964", "file32": "lib/acid.so", "supportsMPE": true}`},
		{d + "lib/acid.so", 0o644, elf(0x28)},
		{d + "roms/readme.txt", 0, "put your ROM here"},
		{d + "Presets/001-Init.xpl", 0, `<x file="%payload-path%/` + skin + `/lib/acid.so"/>`},
	}), "upload")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// 1.8.0 took such a release for an SDK zip: it could not be installed into a Synths folder, and its id and user files were lost.
func TestCatalogZipWithItsOwnPluginJSONIsStillACatalogZip(t *testing.T) {
	p := ownJSONPkg(t)
	if p.Native || p.Plugins[0].ID != "acid" || len(p.Plugins[0].UserData) != 1 || len(p.Fixes) != 0 {
		t.Fatalf("native %v, %+v, fixes %q", p.Native, p.Plugins[0], p.Fixes)
	}
	fs, err := p.NativeFolders("armv7l")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range fs[0].Entries {
		if e.Rel == "plugin.json" {
			n++
			if !strings.Contains(string(e.Data), "supportsMPE") {
				t.Errorf("the author's plugin.json was replaced: %s", e.Data)
			}
		}
		if e.Rel == "mpc-plugin.json" {
			t.Error("the old installer's manifest got in")
		}
	}
	if n != 1 {
		t.Errorf("%d plugin.json files", n)
	}
	fd := newFakeDevice(t)
	syn, _ := seed(t, fd)
	d, err := Dial("127.0.0.1", "secret", fd.cfg())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	r, _ := d.Info.root(syn)
	j := &Job{ID: "x"}
	if err := RunInstall(d, r, []Item{{Pkg: p}}, t.TempDir(), j, nil); err != nil {
		t.Fatalf("the Synths way: %v\n%s", err, jobLog(j))
	}
}

// Updating a plugin in VST2 Plugins replaced its whole folder: the ROMs and kits people had put in it were deleted.
func TestUpdateKeepsTheUsersOwnFiles(t *testing.T) {
	_, cfg, usb, _ := nativeDevice(t)
	d, err := Dial("127.0.0.1", "secret", cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	d.MakeVST2(usb)
	drive, _ := d.Info.vdrive(usb)
	install := func(p *Package) string {
		j := &Job{ID: "u"}
		if err := RunNativeInstall(d, drive, []Item{{Pkg: p}}, t.TempDir(), j, nil); err != nil {
			t.Fatal(err, jobLog(j))
		}
		return jobLog(j)
	}
	has := func(dir, rel, want string) {
		t.Helper()
		if b, err := os.ReadFile(filepath.Join(dir, rel)); err != nil || (want != "" && string(b) != want) {
			t.Errorf("%s: %q %v", rel, b, err)
		}
	}
	acid := filepath.Join(usb, VST2Dir, "Acme - VST - Acid")
	install(ownJSONPkg(t))
	os.MkdirAll(filepath.Join(acid, "roms", "bank a"), 0o755)
	os.WriteFile(filepath.Join(acid, "roms", "bank a", "my rom.bin"), []byte("mine"), 0o644)
	os.WriteFile(filepath.Join(acid, "stale.txt"), []byte("old"), 0o644)
	log := install(ownJSONPkg(t))
	has(acid, "roms/bank a/my rom.bin", "mine")
	has(acid, "roms/readme.txt", "")
	has(acid, "Presets/001-Init.xpl", `<x file="`+filepath.Join(usb, VST2Dir)+`/Acme - VST - Acid/lib/acid.so"/>`)
	if _, err := os.Stat(filepath.Join(acid, "stale.txt")); err == nil {
		t.Error("a file of the old version that is not the user's stayed")
	}
	if !strings.Contains(log, "Your own files are kept: roms") {
		t.Errorf("the log does not say so:\n%s", log)
	}
	// an SDK zip does not say which files are the user's: extra files in Content stay, shipped ones are the new version's
	wob := filepath.Join(usb, VST2Dir, "Acme - VST - Wobble")
	sdk := func() *Package {
		p, err := openZip(t, wobble("Acme - VST - Wobble", wobbleJSON))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	install(sdk())
	os.WriteFile(filepath.Join(wob, "Content", "my kick.wav"), []byte("mine"), 0o644)
	os.WriteFile(filepath.Join(wob, "Content", "kick.wav"), []byte("changed"), 0o644)
	log = install(sdk())
	has(wob, "Content/my kick.wav", "mine")
	has(wob, "Content/kick.wav", "RIFF")
	if !strings.Contains(log, "1 file(s) in Content") {
		t.Errorf("the log does not say so:\n%s", log)
	}
	if left, _ := filepath.Glob(filepath.Join(usb, ".mpc-installer-stage*")); len(left) != 0 {
		t.Errorf("left behind: %q", left)
	}
}

// One plugin that cannot go on this MPC does not stop the others.
func TestOnePluginThatDoesNotFitIsSkipped(t *testing.T) {
	_, cfg, usb, _ := nativeDevice(t)
	d, err := Dial("127.0.0.1", "secret", cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	d.MakeVST2(usb)
	drive, _ := d.Info.vdrive(usb)
	j := &Job{ID: "s"}
	err = RunNativeInstall(d, drive, []Item{{Pkg: catalogPkg(t, 0xB7, "Acme - VST - Big")}, {Catalog: &CatPlugin{Name: "Sixty", Gen2Only: true}}, {Pkg: ownJSONPkg(t)}}, t.TempDir(), j, nil)
	if err == nil || !strings.Contains(err.Error(), "2 of 3") || !strings.Contains(err.Error(), "Sixty") {
		t.Errorf("result: %v", err)
	}
	if _, err := os.Stat(filepath.Join(usb, VST2Dir, "Acme - VST - Acid", "plugin.json")); err != nil {
		t.Error("the one that fits did not go in", jobLog(j))
	}
}

// MPC 3.11 takes being stopped in its first moments for a crash and switches plugins off: settleMPC waits until it handles SIGTERM.
func TestSettleWaitsUntilMPCHandlesTheStop(t *testing.T) {
	if _, err := os.Stat("/proc/self/status"); err != nil {
		t.Skip("needs /proc")
	}
	mpc := exec.Command("sh", "-c", `sleep 1.5; trap 'exit 0' TERM; while :; do sleep 0.2; done`)
	if err := mpc.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { mpc.Process.Kill(); mpc.Wait() }()
	run := func() (string, time.Duration) {
		at := time.Now()
		b, err := exec.Command("sh", "-c", fmt.Sprintf("pidof() { [ \"$1\" = MPC ] && echo %d; }\n%s", mpc.Process.Pid, settleMPC)).CombinedOutput()
		if err != nil {
			t.Fatal(err, string(b))
		}
		return string(b), time.Since(at)
	}
	if out, took := run(); took < time.Second || took > 10*time.Second || !strings.Contains(out, "Waiting for MPC") {
		t.Errorf("MPC just started: %q after %v", out, took)
	}
	if out, took := run(); took > time.Second || out != "" {
		t.Errorf("MPC up: %q after %v", out, took)
	}
	for name, script := range map[string]string{"install": installScript("/s", "/a", "/t", []*Package{{Defer: true, Plugins: []Manifest{{ID: "x"}}}}),
		"remove": removeScript("/t", "/set", nil), "register": registerScript("/t", "/set", "")} {
		if s, stop := strings.Index(script, settleMPC), strings.Index(script, "systemctl stop $SVC"); s < 0 || stop < s {
			t.Errorf("%s stops MPC without waiting first", name)
		}
	}
}

func TestZipsThatReachOutsideTheirFolderAreRefused(t *testing.T) {
	link := fs.ModeSymlink | 0o777
	for name, c := range map[string]struct {
		ents []zent
		want string
	}{
		"a file inside a linked folder": {append(wobble("a/b/W", wobbleJSON), zent{"a/b/W/x", link, "../../b"}, zent{"a/b/W/x/evil", 0, "!"}), "symbolic link"},
		"a link out of the plugin":      {append(wobble("a/b/W", wobbleJSON), zent{"a/b/W/x", link, "../../b"}), "outside the plugin's folder"},
		"the same file twice":           {append(wobble("W", wobbleJSON), zent{"W/VST/wobble-arm32.so", 0, "other"}), "twice"},
		"a line break in a name":        {append(wobble("W", wobbleJSON), zent{"W/a\nb", 0, "x"}), "unsafe path"},
	} {
		p, err := openZip(t, c.ents)
		if err == nil {
			_, err = p.NativeFolders("armv7l")
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// SDK 1.2 zips can carry builds for the MPC software on a Mac or PC: not copied to the MPC.
func TestDesktopBuildsAreLeftOut(t *testing.T) {
	pj := strings.Replace(wobbleJSON, `"file32"`, `"macOS-arm64": "VST/macOS-arm64/Wobble.vst", "windows-intel64": "VST/windows-intel64/wobble.dll", "file32"`, 1)
	ents := append(wobble("Acme - VST - Wobble", pj), zent{"Acme - VST - Wobble/VST/macOS-arm64/Wobble.vst/Contents/MacOS/Wobble", 0o755, strings.Repeat("m", 9000)},
		zent{"Acme - VST - Wobble/VST/windows-intel64/wobble.dll", 0, strings.Repeat("w", 9000)}, zent{"Acme - VST - Wobble/Presets/001-Bass-Deep.xpl", 0, "<x/>"})
	_, fs := mustFolders(t, ents, "aarch64")
	m := entryMap(fs[0])
	for r := range m {
		if strings.Contains(r, "Wobble.vst") || strings.Contains(r, ".dll") {
			t.Errorf("%s is copied", r)
		}
	}
	if _, ok := m["Presets/001-Bass-Deep.xpl"]; !ok || fs[0].Unpacked > 5000 || !strings.Contains(strings.Join(fs[0].Notes, " "), "computer") {
		t.Errorf("%d bytes, notes %q", fs[0].Unpacked, fs[0].Notes)
	}
}

func TestMinOS(t *testing.T) {
	c := CatPlugin{Name: "New", MinOS: "3.10.1"}
	for _, x := range []struct {
		c    CatPlugin
		i    DeviceInfo
		fits bool
	}{
		{c, DeviceInfo{Arch: "armv7l", MPCVersion: "3.9.1.4"}, false}, {c, DeviceInfo{Arch: "armv7l", MPCVersion: "3.11.0.7"}, true}, {c, DeviceInfo{Arch: "armv7l", Firmware: "3.9.0"}, false},
		{c, DeviceInfo{Arch: "armv7l"}, true}, {CatPlugin{Name: "S", MinOS: "1.4", Devices: []string{"mpc-sample"}}, DeviceInfo{Arch: "armv7l", Device: "mpc-sample", MPCVersion: "1.3.0"}, false},
	} {
		if _, err := x.c.For(x.i); (err == nil) != x.fits {
			t.Errorf("%s on %+v: %v", x.c.Name, x.i.MPCVersion, err)
		}
	}
	if !versionAtLeast("3.11.0.7", nativeMinVersion) {
		t.Error("MPC OS 3.11 must count as 3.10.1 or later")
	}
}

// The catalog outgrows any small limit, is only downloaded when it changed, and never comes over plain http.
func TestCatalogBigCachedAndHTTPS(t *testing.T) {
	entry := `{"id":"acid","name":"Acid","distribution":"release","latest":"1.0.0","added":"2026-12-27","min_os":"3.10.1","versions":[{"version":"1.0.0","channel":"stable","url":"https://e.com/a.zip","sha256":"` + strings.Repeat("a", 64) + `","depends":[{"id":"host","rules":[[">=","1.1.1"]],"pick":{"armv7":null}}]}]}`
	big := `{"schema":1,"pad":"` + strings.Repeat("x", 20<<20) + `","plugins":[` + entry + `]}`
	sent := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/plain" {
			http.Redirect(w, r, "http://127.0.0.1:1/x", 302)
			return
		}
		w.Header().Set("ETag", `"one"`)
		if r.Header.Get("If-None-Match") == `"one"` {
			w.WriteHeader(304)
			return
		}
		sent++
		w.Write([]byte(big))
	}))
	defer srv.Close()
	old := catalogClient
	catalogClient = srv.Client()
	catalogClient.CheckRedirect = onlyHTTPS
	defer func() { catalogClient = old }()
	h := newHarness(t)
	h.app.catalogURL = srv.URL + "/c.json"
	for i := 0; i < 2; i++ {
		_, b := h.do("GET", "/api/catalog?fresh=1", nil, nil)
		if !strings.Contains(string(b), `"added":"2026-12-27"`) || !strings.Contains(string(b), `"depends":[{"id":"host"`) {
			t.Fatalf("%.300s", b)
		}
		h.app.mu.Lock()
		h.app.catAt = time.Now().Add(-time.Minute)
		h.app.mu.Unlock()
	}
	if sent != 1 {
		t.Errorf("downloaded %d times", sent)
	}
	if _, err := FetchCatalog(srv.URL + "/plain"); err == nil || !strings.Contains(err.Error(), "not https") {
		t.Errorf("redirect to http: %v", err)
	}
}

// A device with another key than the remembered one is not sent the password, until the person accepts the new key.
func TestChangedKeyDoesNotGetThePassword(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	h := newHarness(t)
	saveRemembered(remembered{Host: "127.0.0.1", Password: "secret", Key: "SHA256:another"})
	resp, b := h.do("POST", "/api/connect", jsonBody(map[string]any{"host": "127.0.0.1", "password": "secret", "remember": true}), nil)
	var out struct {
		KeyChanged struct{ Old, New string } `json:"keyChanged"`
	}
	json.Unmarshal(b, &out)
	if resp.StatusCode != 409 || out.KeyChanged.Old != "SHA256:another" || out.KeyChanged.New == "" || h.fd.pwAsked.Load() != 0 {
		t.Fatalf("%d %s, password sent %d times", resp.StatusCode, b, h.fd.pwAsked.Load())
	}
	resp, b = h.do("POST", "/api/connect", jsonBody(map[string]any{"host": "127.0.0.1", "password": "secret", "remember": true, "trust": out.KeyChanged.New}), nil)
	if r, _ := loadRemembered(); resp.StatusCode != 200 || r.Key != out.KeyChanged.New {
		t.Fatalf("accepted: %d %s, remembered %q", resp.StatusCode, b, r.Key)
	}
	if resp, b = h.do("POST", "/api/connect", jsonBody(map[string]any{"host": "127.0.0.1", "password": "secret"}), nil); resp.StatusCode != 200 {
		t.Fatalf("the next time: %d %s", resp.StatusCode, b)
	}
}

// The page asks for the job's log all the time: reading the device again after a job must not hold that up, nor may the
// connection be taken away from a running job.
func TestTheAppAnswersWhileTheDeviceIsRead(t *testing.T) {
	h := newHarness(t)
	h.do("POST", "/api/connect", jsonBody(map[string]any{"host": "127.0.0.1", "password": "secret"}), nil)
	h.app.job = &Job{ID: "j", State: "running"}
	os.WriteFile(filepath.Join(h.fd.shims, "uname"), []byte("#!/bin/sh\nsleep 2; echo armv7l\n"), 0o755)
	done := make(chan bool)
	go func() { h.app.rescan(h.app.dev); close(done) }()
	time.Sleep(300 * time.Millisecond)
	at := time.Now()
	h.do("GET", "/api/job?since=0", nil, nil)
	if took := time.Since(at); took > time.Second {
		t.Errorf("the log took %v", took)
	}
	for _, p := range []string{"/api/disconnect", "/api/connect"} {
		if resp, _ := h.do("POST", p, jsonBody(map[string]any{"host": "127.0.0.1", "password": "secret"}), nil); resp.StatusCode != 409 {
			t.Errorf("%s during a job: %d", p, resp.StatusCode)
		}
	}
	<-done
}

func TestSwitchedOffPluginsAreNoticed(t *testing.T) {
	fd, cfg, _, _ := nativeDevice(t)
	set := filepath.Join(fd.dir, "Settings", "MPC", "MPC.settings")
	for want, body := range map[string]string{
		"off": `<VALUE name="Enhancements.Enabled" val="0"/>` + "\n" + `<VALUE name="Enhancements.VST2Support" val="1"/>`,
		"on":  `<VALUE name="Enhancements.Enabled" val="1"/>` + "\n" + `<VALUE name="Enhancements.VST2Support" val="1"/>`, "": "",
	} {
		os.WriteFile(set, []byte("<PROPERTIES>\n"+body+"\n</PROPERTIES>"), 0o644)
		d, err := Dial("127.0.0.1", "secret", cfg)
		if err != nil {
			t.Fatal(err)
		}
		if d.Info.Plugins310 != want {
			t.Errorf("%q, want %q", d.Info.Plugins310, want)
		}
		d.Close()
	}
}

func TestDiscoverFindsAnMPC(t *testing.T) {
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	ssh, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ssh.Close()
	rr := func(name []byte, typ uint16, data []byte) []byte {
		b := append(append([]byte{}, name...), 0, 0, 0, 1, 0, 0, 0, 60, 0, 0)
		binary.BigEndian.PutUint16(b[len(name):], typ)
		binary.BigEndian.PutUint16(b[len(b)-2:], uint16(len(data)))
		return append(b, data...)
	}
	go func() {
		buf := make([]byte, 2000)
		for {
			_, from, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			inst := append(append([]byte{5}, "a.b-1"...), dnsName(mdnsService)...)
			txt := "device-name=MPC XL  A125<b>"
			pkt := []byte{0, 0, 0x84, 0, 0, 0, 0, 1, 0, 0, 0, 3}
			pkt = append(pkt, rr(dnsName(mdnsService), 12, inst)...)
			pkt = append(pkt, rr(inst, 33, append([]byte{0, 0, 0, 0, 0, 1}, dnsName("mpc-xl.local")...))...)
			pkt = append(pkt, rr(inst, 16, append([]byte{byte(len(txt))}, txt...))...)
			pkt = append(pkt, rr(dnsName("mpc-xl.local"), 1, []byte{127, 0, 0, 1})...)
			pc.WriteToUDP([]byte{1, 2, 3}, from)                                               // noise
			pc.WriteToUDP([]byte{0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0xC0, 12, 0, 1, 0}, from) // a name that points at itself
			pc.WriteToUDP(pkt, from)
		}
	}()
	oa, ow := mdnsAddr, mdnsWait
	mdnsAddr, mdnsWait = pc.LocalAddr().String(), time.Second
	defer func() { mdnsAddr, mdnsWait = oa, ow }()
	_, port, _ := net.SplitHostPort(ssh.Addr().String())
	got, err := Discover(port)
	if err != nil || len(got) != 1 || got[0] != (Found{Model: "MPC XL", Address: "127.0.0.1", Ready: true}) {
		t.Fatalf("%+v %v", got, err)
	}
}

func jsonBody(v any) io.Reader { b, _ := json.Marshal(v); return bytes.NewReader(b) }
