package main

// asa-mirror serve: the mirror's page (HTTPS :8090, password), and the proxy that
// brings users to the projects: :443/:80 by domain, and one plain-HTTP port per
// project (8101, 8102, ...) for access by IP.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/scrypt"
)

//go:embed ui.html
var uiHTML []byte

type config struct {
	UI        int            `json:"ui"`
	HTTP      int            `json:"http"`
	HTTPS     int            `json:"https"`
	SitePorts map[string]int `json:"sitePorts"`
}

var (
	cfgMu sync.Mutex
	cfg   config
)

func loadConfig() {
	cfg = config{UI: 8090, HTTP: 80, HTTPS: 443}
	if b, err := os.ReadFile(filepath.Join(stateDir, "conf.json")); err == nil {
		json.Unmarshal(b, &cfg)
	}
	if cfg.SitePorts == nil {
		cfg.SitePorts = map[string]int{}
	}
}

func saveConfig() {
	b, _ := json.MarshalIndent(cfg, "", "  ")
	writeFileAtomic(filepath.Join(stateDir, "conf.json"), b, 0o600)
}

// ---------------------------------------------------------------- certificates

type certs struct {
	ca    *x509.Certificate
	caKey *ecdsa.PrivateKey
	caPEM []byte
	mu    sync.Mutex
	leaf  map[string]*tls.Certificate
}

func loadCA() (*certs, error) {
	kp, cp := filepath.Join(stateDir, "ca.key"), filepath.Join(stateDir, "ca.crt")
	if _, err := os.Stat(cp); err != nil {
		key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		host, _ := os.Hostname()
		tpl := &x509.Certificate{SerialNumber: serial(), Subject: pkix.Name{CommonName: "asa-mirror local CA (" + host + ")"},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(10, 0, 0), IsCA: true, BasicConstraintsValid: true,
			KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign, MaxPathLenZero: true}
		der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
		if err != nil {
			return nil, err
		}
		kb, _ := x509.MarshalECPrivateKey(key)
		if err := writeFileAtomic(kp, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
			return nil, err
		}
		if err := writeFileAtomic(cp, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
			return nil, err
		}
	}
	kb, err := os.ReadFile(kp)
	if err != nil {
		return nil, err
	}
	cb, err := os.ReadFile(cp)
	if err != nil {
		return nil, err
	}
	kblk, _ := pem.Decode(kb)
	cblk, _ := pem.Decode(cb)
	if kblk == nil || cblk == nil {
		return nil, errors.New("ca files damaged")
	}
	key, err := x509.ParseECPrivateKey(kblk.Bytes)
	if err != nil {
		return nil, err
	}
	ca, err := x509.ParseCertificate(cblk.Bytes)
	if err != nil {
		return nil, err
	}
	return &certs{ca: ca, caKey: key, caPEM: cb, leaf: map[string]*tls.Certificate{}}, nil
}

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	return n
}

func localIPs() []net.IP {
	ips := []net.IP{net.ParseIP("127.0.0.1")}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() {
			ips = append(ips, n.IP)
		}
	}
	return ips
}

func (c *certs) get(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	name := strings.ToLower(hello.ServerName)
	c.mu.Lock()
	defer c.mu.Unlock()
	if l, ok := c.leaf[name]; ok && time.Now().Before(l.Leaf.NotAfter.Add(-24*time.Hour)) {
		return l, nil
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	host, _ := os.Hostname()
	dns := []string{"localhost", host}
	if name != "" && net.ParseIP(name) == nil {
		dns = append(dns, name)
	}
	tpl := &x509.Certificate{SerialNumber: serial(), Subject: pkix.Name{CommonName: firstNonEmpty(name, host)},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(1, 0, 0), DNSNames: dns, IPAddresses: localIPs(),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, c.ca, &key.PublicKey, c.caKey)
	if err != nil {
		return nil, err
	}
	leaf, _ := x509.ParseCertificate(der)
	l := &tls.Certificate{Certificate: [][]byte{der, c.ca.Raw}, PrivateKey: key, Leaf: leaf}
	c.leaf[name] = l
	return l, nil
}

func firstNonEmpty(a ...string) string {
	for _, s := range a {
		if s != "" {
			return s
		}
	}
	return ""
}

// ---------------------------------------------------------------- proxy

type routes struct {
	mu     sync.RWMutex
	byHost map[string]string // host -> ip:port
	bySite map[string]string
}

var rt = &routes{byHost: map[string]string{}, bySite: map[string]string{}}

func (r *routes) refresh() {
	h, s := map[string]string{}, map[string]string{}
	for _, st := range sitesStatus(false) {
		if !st.Running {
			continue
		}
		ip := containerIP(entryContainer(&st.Manifest))
		if ip == "" {
			continue
		}
		t := net.JoinHostPort(ip, strconv.Itoa(portOf(&st.Manifest)))
		s[st.Site] = t
		h[st.Site+".mirror"] = t
		for _, d := range st.Domains {
			h[strings.ToLower(d)] = t
		}
		for _, r := range st.Routes {
			if rip := containerIP(sysContainer(st.Site, r.Container)); rip != "" {
				h[strings.ToLower(r.Domain)] = net.JoinHostPort(rip, strconv.Itoa(r.Port))
			}
		}
		ensureSitePort(st.Site)
	}
	r.mu.Lock()
	r.byHost, r.bySite = h, s
	r.mu.Unlock()
}

func (r *routes) host(h string) string {
	if hh, _, err := net.SplitHostPort(h); err == nil {
		h = hh
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.byHost[strings.ToLower(h)]
}

func proxyTo(target func(*http.Request) string, proto string) http.Handler {
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(&url.URL{Scheme: "http", Host: pr.In.Context().Value(targetKey{}).(string)})
			pr.Out.Host = pr.In.Host // the app sees its own domain
			pr.SetXForwarded()
			pr.Out.Header.Set("X-Forwarded-Proto", proto)
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			http.Error(w, "the project is not answering: "+err.Error(), http.StatusBadGateway)
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t := target(r)
		if t == "" {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintf(w, "asa-mirror: no project for %q here. Mirror page: https://%s:%d/\n", r.Host, hostOnly(r.Host), cfg.UI)
			return
		}
		rp.ServeHTTP(w, r.WithContext(contextWith(r, t)))
	})
}

type targetKey struct{}

func contextWith(r *http.Request, t string) context.Context {
	return context.WithValue(r.Context(), targetKey{}, t)
}

func hostOnly(h string) string {
	if hh, _, err := net.SplitHostPort(h); err == nil {
		return hh
	}
	return h
}

var (
	sitePortMu sync.Mutex
	sitePortUp = map[string]bool{}
)

// ensureSitePort gives every project a fixed plain-HTTP port (kept in conf.json).
func ensureSitePort(site string) {
	sitePortMu.Lock()
	defer sitePortMu.Unlock()
	if sitePortUp[site] {
		return
	}
	cfgMu.Lock()
	p, ok := cfg.SitePorts[site]
	if !ok {
		used := map[int]bool{}
		for _, v := range cfg.SitePorts {
			used[v] = true
		}
		for p = 8101; used[p]; p++ {
		}
		cfg.SitePorts[site] = p
		saveConfig()
	}
	cfgMu.Unlock()
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", p))
	if err != nil {
		log.Printf("port %d for %s: %v", p, site, err)
		return
	}
	sitePortUp[site] = true
	h := proxyTo(func(*http.Request) string { rt.mu.RLock(); defer rt.mu.RUnlock(); return rt.bySite[site] }, "http")
	go http.Serve(ln, h)
	log.Printf("%s: http://<this box>:%d", site, p)
}

// ---------------------------------------------------------------- page + API

type job struct {
	mu      sync.Mutex
	Running bool      `json:"running"`
	File    string    `json:"file"`
	Log     []string  `json:"log"`
	Err     string    `json:"err"`
	Done    bool      `json:"done"`
	Started time.Time `json:"started"`
}

var cur = &job{}

func (j *job) logf(format string, a ...any) {
	line := time.Now().Format("15:04:05 ") + fmt.Sprintf(format, a...)
	log.Print("load: " + line)
	j.mu.Lock()
	j.Log = append(j.Log, line)
	j.mu.Unlock()
}

type sessions struct {
	mu sync.Mutex
	m  map[string]time.Time
}

var sess = &sessions{m: map[string]time.Time{}}

func (s *sessions) ok(r *http.Request) bool {
	c, err := r.Cookie("asam")
	if err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	exp, ok := s.m[c.Value]
	return ok && time.Now().Before(exp)
}

var loginMu sync.Mutex

func checkUIPassword(pass string) bool {
	b, err := os.ReadFile(filepath.Join(stateDir, "ui.pass"))
	if err != nil {
		return false
	}
	parts := strings.Split(strings.TrimSpace(string(b)), "$") // scrypt$salt$hash
	if len(parts) != 3 || parts[0] != "scrypt" {
		return false
	}
	salt, _ := hex.DecodeString(parts[1])
	want, _ := hex.DecodeString(parts[2])
	got, err := scrypt.Key([]byte(pass), salt, 1<<15, 8, 1, 32)
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}

func cmdSetPassword() error {
	mirrorEnv()
	pass, err := readPassword("password for the mirror page: ", true)
	if err != nil {
		return err
	}
	if len([]rune(pass)) < 10 {
		return errors.New("at least 10 characters")
	}
	salt := make([]byte, 16)
	rand.Read(salt)
	h, err := scrypt.Key([]byte(pass), salt, 1<<15, 8, 1, 32)
	if err != nil {
		return err
	}
	os.MkdirAll(stateDir, 0o700)
	if err := writeFileAtomic(filepath.Join(stateDir, "ui.pass"), []byte("scrypt$"+hex.EncodeToString(salt)+"$"+hex.EncodeToString(h)+"\n"), 0o600); err != nil {
		return err
	}
	fmt.Println("mirror page password set")
	return nil
}

type backupFile struct {
	Path     string    `json:"path"`
	Size     int64     `json:"size"`
	Site     string    `json:"site"`
	Day      string    `json:"day"`
	Commit   string    `json:"commit"`
	Modified time.Time `json:"modified"`
	Problem  string    `json:"problem,omitempty"`
}

// where a USB stick, a Windows download folder (WSL) or an upload ends up
var scanGlobs = []string{
	"/media/*/*", "/media/*/*/*", "/media/*/*/*/*",
	"/run/media/*/*/*", "/run/media/*/*/*/*",
	"/mnt/*/*", "/mnt/*/*/*",
	"/mnt/*/Users/*/Downloads/*", "/mnt/*/Users/*/Downloads/Telegram Desktop/*",
	"/mnt/*/Users/*/Desktop/*", "/mnt/*/Users/*/Documents/*",
	"/root/*", "/root/Downloads/*", "/home/*/*", "/home/*/Downloads/*", "/home/*/Downloads/Telegram Desktop/*",
}

// a whole backup, or the first part of one sent in pieces
var backupSuffixes = []string{".asamirror", ".asamirror.001"}

var partName = regexp.MustCompile(`^[^./][^/]*\.asamirror(\.\d{3})?$`)

func findBackups() []backupFile {
	seen := map[string]bool{}
	res := []backupFile{} // [] not null: the page reads .length
	globs := append(append([]string{}, scanGlobs...), filepath.Join(stateDir, "inbox", "*"))
	for _, g := range globs {
		for _, suf := range backupSuffixes {
			ms, _ := filepath.Glob(g + suf)
			for _, p := range ms {
				if seen[p] {
					continue
				}
				seen[p] = true
				fi, err := os.Stat(p)
				if err != nil || !fi.Mode().IsRegular() {
					continue
				}
				_, size, perr := backupParts(p)
				m, _, _, f, err := openBackup(p)
				if err != nil && perr == nil {
					continue
				}
				b := backupFile{Path: p, Size: size, Modified: fi.ModTime()}
				if f != nil {
					f.Close()
					if m.Part == "app" {
						continue // loaded through its nightly file
					}
					b.Site, b.Day, b.Commit = m.Site, m.Day, m.Commit
					if m.App != "" && findApp(p, m.App) == "" && !haveImages(m.Images) {
						perr = fmt.Errorf("its program file %s is not here (upload it too)", m.App)
					}
				}
				if perr != nil {
					b.Problem = perr.Error()
				}
				res = append(res, b)
			}
		}
	}
	sort.Slice(res, func(i, j int) bool { return res[i].Day > res[j].Day })
	return res
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func uiHandler(ca *certs) http.Handler {
	mux := http.NewServeMux()
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !sess.ok(r) {
				http.Error(w, "login required", http.StatusUnauthorized)
				return
			}
			// a custom header cannot be sent cross-site without CORS: blocks CSRF on top of SameSite
			if r.Method != http.MethodGet && r.Header.Get("X-Asam") != "1" {
				http.Error(w, "bad request", http.StatusForbidden)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'unsafe-inline'; style-src 'unsafe-inline'")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Write(uiHTML)
	})
	mux.HandleFunc("GET /ca.crt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-x509-ca-cert")
		w.Header().Set("Content-Disposition", `attachment; filename="asa-mirror-ca.crt"`)
		w.Write(ca.caPEM)
	})
	mux.HandleFunc("POST /api/login", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Asam") != "1" {
			http.Error(w, "bad request", http.StatusForbidden)
			return
		}
		var in struct{ Password string }
		json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in)
		loginMu.Lock() // one attempt at a time, 1 s per failure
		ok := checkUIPassword(in.Password)
		if !ok {
			time.Sleep(time.Second)
		}
		loginMu.Unlock()
		if !ok {
			http.Error(w, "wrong password", http.StatusUnauthorized)
			return
		}
		b := make([]byte, 32)
		rand.Read(b)
		tok := hex.EncodeToString(b)
		sess.mu.Lock()
		sess.m[tok] = time.Now().Add(12 * time.Hour)
		sess.mu.Unlock()
		http.SetCookie(w, &http.Cookie{Name: "asam", Value: tok, Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode, MaxAge: 12 * 3600})
		writeJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /api/logout", auth(func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("asam"); err == nil {
			sess.mu.Lock()
			delete(sess.m, c.Value)
			sess.mu.Unlock()
		}
		writeJSON(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("GET /api/status", auth(func(w http.ResponseWriter, r *http.Request) {
		host, _ := os.Hostname()
		var ips []string
		for _, ip := range localIPs()[1:] {
			ips = append(ips, ip.String())
		}
		cfgMu.Lock()
		ports := map[string]int{}
		for k, v := range cfg.SitePorts {
			ports[k] = v
		}
		cfgMu.Unlock()
		writeJSON(w, map[string]any{"host": host, "ips": ips, "sites": sitesStatus(true), "ports": ports, "version": version})
	}))
	mux.HandleFunc("GET /api/outbox", auth(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, recentOut(100)) }))
	mux.HandleFunc("POST /api/telegram", auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Unit string
			From int64
			Text string
		}
		json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in)
		if !validSite(in.Unit) || in.From <= 0 || in.Text == "" {
			http.Error(w, "project, Telegram id and text are needed", http.StatusBadRequest)
			return
		}
		msg, err := telegramInject(in.Unit, in.From, in.Text)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		writeJSON(w, msg)
	}))
	mux.HandleFunc("GET /api/files", auth(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, findBackups()) }))
	mux.HandleFunc("POST /api/upload", auth(func(w http.ResponseWriter, r *http.Request) {
		name := filepath.Base(r.URL.Query().Get("name"))
		if !partName.MatchString(name) {
			http.Error(w, "only .asamirror files (or their parts .001, .002, ...)", http.StatusBadRequest)
			return
		}
		dir := filepath.Join(stateDir, "inbox")
		os.MkdirAll(dir, 0o700)
		dst := filepath.Join(dir, name)
		f, err := os.OpenFile(dst+".part", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		_, err = io.Copy(f, r.Body)
		f.Close()
		if err == nil {
			err = os.Rename(dst+".part", dst)
		}
		if err != nil {
			os.Remove(dst + ".part")
			http.Error(w, "upload failed: "+err.Error(), 500)
			return
		}
		writeJSON(w, map[string]string{"path": dst})
	}))
	mux.HandleFunc("POST /api/load", auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Path, Password string }
		json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in)
		known := false
		for _, b := range findBackups() {
			if b.Path == in.Path && b.Problem != "" {
				http.Error(w, b.Problem, http.StatusBadRequest)
				return
			}
			known = known || b.Path == in.Path
		}
		if !known {
			http.Error(w, "unknown file", http.StatusBadRequest)
			return
		}
		cur.mu.Lock()
		if cur.Running {
			cur.mu.Unlock()
			http.Error(w, "a load is already running", http.StatusConflict)
			return
		}
		cur.Running, cur.Done, cur.Err, cur.Log, cur.File, cur.Started = true, false, "", nil, in.Path, time.Now()
		cur.mu.Unlock()
		go func() {
			err := loadBackup(in.Path, in.Password, cur.logf)
			rt.refresh()
			cur.mu.Lock()
			cur.Running, cur.Done = false, true
			if err != nil {
				cur.Err = err.Error()
			}
			cur.mu.Unlock()
			if err != nil {
				log.Printf("load failed: %v", err)
			}
		}()
		writeJSON(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("GET /api/job", auth(func(w http.ResponseWriter, r *http.Request) {
		cur.mu.Lock()
		defer cur.mu.Unlock()
		writeJSON(w, cur)
	}))
	return mux
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	fs.Parse(args)
	mirrorEnv()
	os.MkdirAll(stateDir, 0o700)
	loadConfig()
	ca, err := loadCA()
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(stateDir, "ui.pass")); err != nil {
		log.Print("no page password yet: run  asa-mirror set-password")
	}
	loadOutbox()
	tlsCfg := &tls.Config{GetCertificate: ca.get, MinVersion: tls.VersionTLS12}
	outside := captureHandler()
	byDomain := proxyTo(func(r *http.Request) string { return rt.host(r.Host) }, "https")
	// from a project: its own (or another loaded project's) domain goes to that project,
	// everything else is "the outside world" and lands in the outbox
	capture := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rt.host(r.Host) != "" {
			byDomain.ServeHTTP(w, r)
			return
		}
		outside.ServeHTTP(w, r)
	})
	// on 80/443 the page's own listeners tell the projects (172.30.x.x) from users;
	// on other ports the capture needs listeners of its own on each mirror network
	startCapture := func(gw string) error {
		if cfg.HTTPS == 443 && cfg.HTTP == 80 {
			return nil
		}
		go (&http.Server{Addr: gw + ":443", Handler: capture, TLSConfig: tlsCfg, ReadHeaderTimeout: 20 * time.Second}).ListenAndServeTLS("", "")
		go (&http.Server{Addr: gw + ":80", Handler: capture, ReadHeaderTimeout: 20 * time.Second}).ListenAndServe()
		return nil
	}
	go func() {
		if err := ensureInfra(func(f string, a ...any) { log.Printf(f, a...) }); err != nil {
			log.Printf("infra: %v", err)
		}
		for {
			rt.refresh()
			refreshIPNames()
			ensureCapture(startCapture)
			time.Sleep(5 * time.Second)
		}
	}()
	listen := func(port int, h http.Handler, withTLS bool) {
		srv := &http.Server{Addr: fmt.Sprintf(":%d", port), Handler: h, ReadHeaderTimeout: 20 * time.Second}
		var err error
		if withTLS {
			srv.TLSConfig = tlsCfg
			err = srv.ListenAndServeTLS("", "")
		} else {
			err = srv.ListenAndServe()
		}
		log.Printf("port %d: %v", port, err)
	}
	go listen(cfg.HTTPS, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fromInside(r) {
			capture.ServeHTTP(w, r)
			return
		}
		byDomain.ServeHTTP(w, r)
	}), true)
	go listen(cfg.HTTP, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fromInside(r) {
			capture.ServeHTTP(w, r)
			return
		}
		if rt.host(r.Host) != "" {
			http.Redirect(w, r, "https://"+hostOnly(r.Host)+r.URL.RequestURI(), http.StatusMovedPermanently)
			return
		}
		if r.URL.Path == "/ca.crt" {
			w.Header().Set("Content-Type", "application/x-x509-ca-cert")
			w.Write(ca.caPEM)
			return
		}
		fmt.Fprintf(w, "asa-mirror. Mirror page: https://%s:%d/   CA certificate: http://%s/ca.crt\n", hostOnly(r.Host), cfg.UI, r.Host)
	}), false)
	log.Printf("asa-mirror %s: page https://<this box>:%d/", version, cfg.UI)
	listen(cfg.UI, uiHandler(ca), true)
	return errors.New("page server stopped")
}
