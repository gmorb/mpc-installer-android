package main

// Finding MPCs on the network, so nobody has to look up an IP address. Every MPC and Force announces an mDNS service,
// "_inmusic-device._tcp" (it is there for Network MIDI, whether or not developer mode is on); its TXT record "device-name" says the
// model and serial number. This asks once from an ordinary UDP port ("legacy unicast", RFC 6762 6.7), so the answers come straight
// back and the phone needs no multicast permission, then tries the SSH port: if it answers, developer mode is on. Same method as
// inMusic's SDK (tools/mpc_discover.py). Everything in the answers comes from the network: it is checked and shown as text only.

import (
	"net"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"encoding/binary"
	"errors"
)

const mdnsService = "_inmusic-device._tcp.local"

// Variables so the test can answer in the network's place.
var (
	mdnsAddr = "224.0.0.251:5353"
	mdnsWait = 3 * time.Second
)

// Found is one MPC on the network.
type Found struct {
	Model   string `json:"model"`
	Address string `json:"address"`
	Ready   bool   `json:"ready"` // its SSH port answers: developer mode is on
}

func dnsName(n string) []byte {
	var b []byte
	for _, l := range strings.Split(strings.TrimSuffix(n, "."), ".") {
		if len(l) > 63 {
			l = l[:63]
		}
		b = append(append(b, byte(len(l))), l...)
	}
	return append(b, 0)
}

func dnsQuery(qs []dnsQ) []byte {
	b := []byte{0, 0, 0, 0, 0, byte(len(qs)), 0, 0, 0, 0, 0, 0}
	for _, q := range qs {
		b = append(b, q.name...)
		b = append(b, 0, q.typ, 0, 1)
	}
	return b
}

type dnsQ struct {
	name []byte
	typ  byte
}

var errDNS = errors.New("bad DNS packet")

// readName reads a possibly compressed name: its labels and the position after it. Pointers may only go backwards, so it ends.
func readName(b []byte, pos int) ([]string, int, error) {
	var labels []string
	end, limit := -1, pos
	for {
		if pos < 0 || pos >= len(b) || len(labels) > 40 {
			return nil, 0, errDNS
		}
		n := int(b[pos])
		switch {
		case n == 0:
			if end < 0 {
				end = pos + 1
			}
			return labels, end, nil
		case n&0xC0 == 0xC0:
			if pos+1 >= len(b) {
				return nil, 0, errDNS
			}
			if end < 0 {
				end = pos + 2
			}
			to := (n&0x3F)<<8 | int(b[pos+1])
			if to >= limit {
				return nil, 0, errDNS
			}
			pos, limit = to, to
		case n&0xC0 != 0 || pos+1+n > len(b):
			return nil, 0, errDNS
		default:
			labels = append(labels, string(b[pos+1:pos+1+n]))
			pos += 1 + n
		}
	}
}

type mdnsDevice struct{ host, name string }

type mdnsState struct {
	dev  map[string]*mdnsDevice // by service instance (its label)
	addr map[string]string      // host name, lower case -> IPv4
}

func (s *mdnsState) device(inst string) *mdnsDevice {
	if s.dev[inst] == nil {
		if len(s.dev) >= 32 { // more than anyone has: something is flooding the network
			return &mdnsDevice{}
		}
		s.dev[inst] = &mdnsDevice{}
	}
	return s.dev[inst]
}

// take reads one answer packet.
func (s *mdnsState) take(b []byte) error {
	if len(b) < 12 {
		return errDNS
	}
	u16 := func(p int) int { return int(binary.BigEndian.Uint16(b[p:])) }
	pos := 12
	for i := 0; i < u16(4); i++ {
		_, p, err := readName(b, pos)
		if err != nil {
			return err
		}
		pos = p + 4
	}
	instOf := func(l []string) (string, bool) {
		if len(l) < 4 || !strings.EqualFold(strings.Join(l[len(l)-3:], "."), mdnsService) {
			return "", false
		}
		return strings.Join(l[:len(l)-3], "."), true
	}
	for i := 0; i < u16(6)+u16(8)+u16(10); i++ {
		name, p, err := readName(b, pos)
		if err != nil || p+10 > len(b) {
			return errDNS
		}
		typ, n := u16(p), u16(p+8)
		p += 10
		if p+n > len(b) {
			return errDNS
		}
		switch typ {
		case 12: // PTR: an instance of the service
			if strings.EqualFold(strings.Join(name, "."), mdnsService) {
				if t, _, err := readName(b, p); err == nil {
					if inst, ok := instOf(t); ok {
						s.device(inst)
					}
				}
			}
		case 33: // SRV: its host name
			if inst, ok := instOf(name); ok && n > 6 {
				if h, _, err := readName(b, p+6); err == nil {
					s.device(inst).host = strings.Join(h, ".")
				}
			}
		case 16: // TXT: device-name=MPC XL  A12502ACVC00706
			if inst, ok := instOf(name); ok {
				for q := p; q < p+n; {
					l := int(b[q])
					if q+1+l > p+n {
						break
					}
					if v, ok := strings.CutPrefix(string(b[q+1:q+1+l]), "device-name="); ok {
						s.device(inst).name = v
					}
					q += 1 + l
				}
			}
		case 1: // A: an address
			if n == 4 && len(s.addr) < 64 {
				s.addr[strings.ToLower(strings.Join(name, "."))] = net.IP(b[p : p+4]).String()
			}
		}
		pos = p + n
	}
	return nil
}

var (
	modelRe  = regexp.MustCompile(`^(MPC|Force)\b`)
	modelBad = regexp.MustCompile(`[^A-Za-z0-9 .+_-]`)
)

// modelOf: "MPC XL  A12502ACVC00706" is the model "MPC XL"; without that record the instance name says it too
// ("9C-B8-B4-60-B7-32-0001-MPC-XL--A125...").
func modelOf(d *mdnsDevice, inst string) string {
	m, _, _ := strings.Cut(strings.TrimSpace(d.name), "  ")
	if m == "" {
		if p := strings.SplitN(inst, "-", 8); len(p) == 8 {
			m, _, _ = strings.Cut(p[7], "--")
			m = strings.ReplaceAll(m, "-", " ")
		}
	}
	m = strings.TrimSpace(modelBad.ReplaceAllString(m, ""))
	if len(m) > 40 {
		m = m[:40]
	}
	return m
}

// Discover looks for MPCs for up to mdnsWait.
func Discover(sshPort string) ([]Found, error) {
	to, err := net.ResolveUDPAddr("udp4", mdnsAddr)
	if err != nil {
		return nil, err
	}
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		return nil, err
	}
	defer pc.Close()
	st := &mdnsState{dev: map[string]*mdnsDevice{}, addr: map[string]string{}}
	complete := func() bool {
		for _, d := range st.dev {
			if d.host == "" || d.name == "" || st.addr[strings.ToLower(d.host)] == "" {
				return false
			}
		}
		return len(st.dev) > 0
	}
	start, next := time.Now(), time.Time{}
	buf := make([]byte, 9000)
	var sendErr error
	sent := false
	for time.Since(start) < mdnsWait && !(complete() && time.Since(start) > mdnsWait/2) {
		if time.Now().After(next) {
			qs := []dnsQ{{dnsName(mdnsService), 12}}
			for inst, d := range st.dev { // what a first answer left out
				if d.host == "" || d.name == "" {
					if len(inst) < 64 {
						n := append(append([]byte{byte(len(inst))}, inst...), dnsName(mdnsService)...)
						qs = append(qs, dnsQ{n, 33}, dnsQ{n, 16})
					}
				} else if st.addr[strings.ToLower(d.host)] == "" {
					qs = append(qs, dnsQ{dnsName(d.host), 1})
				}
				if len(qs) > 16 {
					break
				}
			}
			if _, err := pc.WriteToUDP(dnsQuery(qs), to); err != nil {
				sendErr = err
			} else {
				sent = true
			}
			next = time.Now().Add(600 * time.Millisecond)
		}
		pc.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		n, from, err := pc.ReadFromUDP(buf)
		if err != nil || from.Port != to.Port {
			continue
		}
		st.take(buf[:n]) // a malformed answer is passed over
	}
	if !sent {
		return nil, sendErr
	}
	out := []Found{}
	for inst, d := range st.dev {
		m, a := modelOf(d, inst), st.addr[strings.ToLower(d.host)]
		if a != "" && modelRe.MatchString(m) {
			out = append(out, Found{Model: m, Address: a})
		}
	}
	var wg sync.WaitGroup
	for i := range out {
		wg.Add(1)
		go func(f *Found) {
			defer wg.Done()
			if c, err := net.DialTimeout("tcp", net.JoinHostPort(f.Address, sshPort), 1500*time.Millisecond); err == nil {
				c.Close()
				f.Ready = true
			}
		}(&out[i])
	}
	wg.Wait()
	sort.Slice(out, func(i, j int) bool { return out[i].Model+out[i].Address < out[j].Model+out[j].Address })
	return out, nil
}

// discover: POST /api/discover lists the MPCs on the network.
func (a *App) discover(w http.ResponseWriter, r *http.Request) {
	if !postOnly(w, r) {
		return
	}
	f, err := Discover(a.cfg.Port)
	if err != nil {
		fail(w, 502, "cannot search the network: "+err.Error()+". Check that the phone is on the same Wi-Fi as the MPC")
		return
	}
	writeJSON(w, 200, map[string]any{"found": f})
}
