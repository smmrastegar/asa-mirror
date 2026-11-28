package main

// The outbox: on the mirror nothing leaves the box. The mirror's DNS answers every
// outside name with the mirror itself, and the mirror answers those requests (SMS
// gateways, Telegram, anything else) with a success reply and records them, so the
// one-time codes a project sends at login show up on the mirror page instead.
// The other half of Telegram: the mirror can deliver a user's message to a bot's
// webhook (Telegram login without Telegram).

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

type outMsg struct {
	T     time.Time `json:"t"`
	From  string    `json:"from"` // the project that sent it
	Via   string    `json:"via"`  // service it was meant for
	To    string    `json:"to"`   // phone number / chat id
	Text  string    `json:"text"` // message or code
	Links []string  `json:"links,omitempty"`
	Req   string    `json:"req"`
}

var outbox = struct {
	sync.Mutex
	list []outMsg
}{}

func recordOut(m outMsg) {
	outbox.Lock()
	outbox.list = append(outbox.list, m)
	if len(outbox.list) > 500 {
		outbox.list = outbox.list[len(outbox.list)-500:]
	}
	outbox.Unlock()
	// codes and numbers: root-only file, like the rest of the state
	if f, err := os.OpenFile(filepath.Join(stateDir, "outbox.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
		b, _ := json.Marshal(m)
		f.Write(append(b, '\n'))
		f.Close()
	}
}

func loadOutbox() {
	f, err := os.Open(filepath.Join(stateDir, "outbox.jsonl"))
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var m outMsg
		if json.Unmarshal(sc.Bytes(), &m) == nil {
			outbox.list = append(outbox.list, m)
		}
	}
	if len(outbox.list) > 500 {
		outbox.list = outbox.list[len(outbox.list)-500:]
	}
}

func recentOut(n int) []outMsg {
	outbox.Lock()
	defer outbox.Unlock()
	res := []outMsg{}
	for i := len(outbox.list) - 1; i >= 0 && len(res) < n; i-- {
		res = append(res, outbox.list[i])
	}
	return res
}

// params flattens query, form and top-level JSON fields.
func params(r *http.Request, body []byte) map[string]string {
	p := map[string]string{}
	for k, v := range r.URL.Query() {
		p[k] = strings.Join(v, ",")
	}
	ct := r.Header.Get("Content-Type")
	switch {
	case strings.Contains(ct, "json") || bytes.HasPrefix(bytes.TrimSpace(body), []byte("{")):
		var j map[string]any
		if json.Unmarshal(body, &j) == nil {
			for k, v := range j {
				switch t := v.(type) {
				case string:
					p[k] = t
				case float64:
					p[k] = strconv.FormatFloat(t, 'f', -1, 64)
				case []any, map[string]any:
					b, _ := json.Marshal(t)
					p[k] = string(b)
				}
			}
		}
	case strings.Contains(ct, "form-urlencoded"):
		if v, err := url.ParseQuery(string(body)); err == nil {
			for k := range v {
				p[k] = v.Get(k)
			}
		}
	}
	return p
}

func first(p map[string]string, keys ...string) string {
	for _, k := range keys {
		if v := p[k]; v != "" {
			return v
		}
	}
	return ""
}

var urlRe = regexp.MustCompile(`"url"\s*:\s*"([^"]+)"`)

// describe turns a captured request into who/what, for the services projects use to log people in.
func describe(host, path string, p map[string]string) (to, text string, links []string) {
	to = first(p, "receptor", "mobile", "Mobile", "phone", "phoneNumber", "PhoneNumber", "to", "recipient", "Recipient", "chat_id", "number", "Number")
	switch {
	case strings.Contains(path, "/verify/lookup"): // Kavenegar OTP template
		var tok []string
		for _, k := range []string{"token", "token2", "token3", "token10", "token20"} {
			if p[k] != "" {
				tok = append(tok, p[k])
			}
		}
		text = strings.Join(tok, " ")
		if p["template"] != "" {
			text += "  (template " + p["template"] + ")"
		}
	default:
		text = first(p, "message", "text", "Text", "MessageText", "body", "code", "otp", "Code", "token")
	}
	if m := p["reply_markup"]; m != "" {
		for _, u := range urlRe.FindAllStringSubmatch(m, -1) {
			if strings.HasPrefix(u[1], "https://") || strings.HasPrefix(u[1], "http://") { // shown as links on the page
				links = append(links, u[1])
			}
		}
	}
	return
}

// fakeReply answers like the real service would on success.
func fakeReply(host, path string, p map[string]string) any {
	now := time.Now().Unix()
	switch {
	case strings.HasSuffix(host, "kavenegar.com"):
		return map[string]any{"return": map[string]any{"status": 200, "message": "تایید شد"},
			"entries": []any{map[string]any{"messageid": rand.IntN(1e9), "message": p["message"], "status": 1, "statustext": "ارسال شد",
				"sender": "mirror", "receptor": p["receptor"], "date": now, "cost": 0}}}
	case strings.HasSuffix(host, "telegram.org"):
		method := path[strings.LastIndex(path, "/")+1:]
		switch method {
		case "getMe":
			return map[string]any{"ok": true, "result": map[string]any{"id": 1, "is_bot": true, "first_name": "mirror", "username": "mirror_bot"}}
		case "sendMessage", "sendPhoto", "sendDocument", "editMessageText":
			chat, _ := strconv.ParseInt(p["chat_id"], 10, 64)
			return map[string]any{"ok": true, "result": map[string]any{"message_id": rand.IntN(1e9), "date": now,
				"chat": map[string]any{"id": chat, "type": "private"}, "text": p["text"]}}
		}
		return map[string]any{"ok": true, "result": true}
	}
	return map[string]any{"ok": true, "status": "ok", "success": true}
}

// ipNames: container IP -> project (for the outbox); dns: network prefix ("172.30.232.")
// -> container name/alias -> IP. Docker's own DNS does not forward from internal
// networks, so the mirror's DNS also answers the projects' own service names.
var ipNames = struct {
	sync.RWMutex
	m       map[string]string
	dns     map[string]map[string]string
	lastRun time.Time
}{m: map[string]string{}, dns: map[string]map[string]string{}}

func refreshIPNames() {
	ipNames.Lock()
	if time.Since(ipNames.lastRun) < time.Second {
		ipNames.Unlock()
		return
	}
	ipNames.lastRun = time.Now()
	ipNames.Unlock()
	out, err := dk("ps", "-q")
	if err != nil || out == "" {
		return
	}
	out, err = dk(append([]string{"inspect", "-f", "{{.Name}}\t{{json .NetworkSettings.Networks}}"}, strings.Fields(out)...)...)
	if err != nil {
		return
	}
	m, d := map[string]string{}, map[string]map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		name, nets, ok := strings.Cut(l, "\t")
		if !ok {
			continue
		}
		name = strings.TrimPrefix(name, "/")
		var nw map[string]struct {
			IPAddress string
			Aliases   []string
			DNSNames  []string
		}
		json.Unmarshal([]byte(nets), &nw)
		for _, n := range nw {
			if n.IPAddress == "" {
				continue
			}
			m[n.IPAddress] = strings.TrimPrefix(name, "asam-site-")
			pfx := n.IPAddress[:strings.LastIndex(n.IPAddress, ".")+1]
			if d[pfx] == nil {
				d[pfx] = map[string]string{}
			}
			for _, a := range append(append([]string{name}, n.Aliases...), n.DNSNames...) {
				d[pfx][strings.ToLower(a)] = n.IPAddress
			}
		}
	}
	ipNames.Lock()
	ipNames.m, ipNames.dns = m, d
	ipNames.Unlock()
}

// lookupService resolves a project's own service name (no dots) on the asker's network.
func lookupService(from net.IP, name string) (string, bool) {
	s := from.String()
	pfx := s[:strings.LastIndex(s, ".")+1]
	for try := 0; try < 2; try++ {
		ipNames.RLock()
		ip, ok := ipNames.dns[pfx][name]
		ipNames.RUnlock()
		if ok {
			return ip, true
		}
		if try == 0 {
			ipNames.Lock()
			ipNames.lastRun = time.Time{} // a container that just started: look again now
			ipNames.Unlock()
			refreshIPNames()
		}
	}
	return "", false
}

func fromInside(r *http.Request) bool {
	ip := net.ParseIP(hostOnly(r.RemoteAddr))
	return ip != nil && insideNet.Contains(ip)
}

var _, insideNet, _ = net.ParseCIDR("172.30.0.0/16") // every mirror network lives here

func captureHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		host := strings.ToLower(hostOnly(r.Host))
		ipNames.RLock()
		from := ipNames.m[hostOnly(r.RemoteAddr)]
		ipNames.RUnlock()
		p := params(r, body)
		to, text, links := describe(host, r.URL.Path, p)
		path := r.URL.Path
		if strings.HasSuffix(host, "telegram.org") { // hide the bot token
			path = regexp.MustCompile(`/bot[^/]+/`).ReplaceAllString(path, "/bot…/")
		}
		recordOut(outMsg{T: time.Now(), From: from, Via: host, To: to, Text: text, Links: links, Req: r.Method + " " + host + path})
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(fakeReply(host, r.URL.Path, p))
	})
}

// ---------------------------------------------------------------- DNS

// serveDNS answers every A question on one mirror network with that network's gateway (the mirror).
func serveDNS(gw string) error {
	pc, err := net.ListenPacket("udp", gw+":53")
	if err != nil {
		return err
	}
	ip4 := net.ParseIP(gw).To4()
	go func() {
		buf := make([]byte, 1500)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			var p dnsmessage.Parser
			h, err := p.Start(buf[:n])
			if err != nil {
				continue
			}
			q, err := p.Question()
			if err != nil {
				continue
			}
			name := strings.ToLower(strings.TrimSuffix(q.Name.String(), "."))
			answer, rcode := ip4, dnsmessage.RCodeSuccess
			if !strings.Contains(name, ".") { // a service name of the project itself ("backend")
				answer = nil
				if ip, ok := lookupService(addr.(*net.UDPAddr).IP, name); ok {
					answer = net.ParseIP(ip).To4()
				} else {
					rcode = dnsmessage.RCodeNameError
				}
			}
			b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: h.ID, Response: true, Authoritative: true, RecursionDesired: h.RecursionDesired, RecursionAvailable: true, RCode: rcode})
			b.EnableCompression()
			b.StartQuestions()
			b.Question(q)
			b.StartAnswers()
			if q.Type == dnsmessage.TypeA && answer != nil {
				b.AResource(dnsmessage.ResourceHeader{Name: q.Name, Class: dnsmessage.ClassINET, TTL: 10}, dnsmessage.AResource{A: [4]byte(answer)})
			}
			if msg, err := b.Finish(); err == nil {
				pc.WriteTo(msg, addr)
			}
		}
	}()
	return nil
}

// mirrorGateways lists the gateway (= the mirror's address) of every mirror network.
func mirrorGateways() []string {
	out, err := dk("network", "ls", "--filter", "name=asam", "--format", "{{.Name}}")
	if err != nil {
		return nil
	}
	var gws []string
	for _, n := range strings.Fields(out) {
		if gw, err := dk("network", "inspect", "-f", "{{range .IPAM.Config}}{{.Gateway}}{{end}}", n); err == nil && gw != "" {
			gws = append(gws, gw)
		}
	}
	return gws
}

var capUp = map[string]bool{}

// ensureCapture starts DNS (and, when the page does not hold 80/443, the capture listeners) per network.
func ensureCapture(certsGet func(string) error) {
	for _, gw := range mirrorGateways() {
		if capUp[gw] {
			continue
		}
		if err := serveDNS(gw); err != nil {
			log.Printf("dns on %s: %v", gw, err)
			continue
		}
		if err := certsGet(gw); err != nil {
			log.Printf("capture on %s: %v", gw, err)
		}
		capUp[gw] = true
		log.Printf("outbox: DNS and capture on %s", gw)
	}
}

// ---------------------------------------------------------------- Telegram, the inbound half

// telegramInject delivers a message from a Telegram user to a project's bot webhook,
// the way Telegram would, and records the bot's reply.
func telegramInject(unit string, fromID int64, text string) (outMsg, error) {
	m, err := readManifest(filepath.Join(siteDir(unit), "current"))
	if err != nil {
		return outMsg{}, err
	}
	if m.Telegram == nil || m.Telegram.WebhookPath == "" {
		return outMsg{}, errors.New(unit + " has no Telegram login settings")
	}
	secret := unitEnv(m, m.Telegram.SecretEnv)
	ip := containerIP(entryContainer(m))
	if ip == "" {
		return outMsg{}, errors.New(unit + " is not running")
	}
	upd := map[string]any{"update_id": rand.IntN(1e9), "message": map[string]any{
		"message_id": rand.IntN(1e6), "date": time.Now().Unix(), "text": text,
		"from":     map[string]any{"id": fromID, "is_bot": false, "first_name": "Mirror user"},
		"chat":     map[string]any{"id": fromID, "type": "private", "first_name": "Mirror user"},
		"entities": botEntities(text)}}
	b, _ := json.Marshal(upd)
	req, _ := http.NewRequest("POST", fmt.Sprintf("http://%s:%d%s", ip, portOf(m), m.Telegram.WebhookPath), bytes.NewReader(b))
	req.Host = healthHost(m)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-Proto", "https")
	if secret != "" {
		req.Header.Set("X-Telegram-Bot-Api-Secret-Token", secret)
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return outMsg{}, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return outMsg{}, fmt.Errorf("the bot answered %d: %s", resp.StatusCode, lastLines(string(body), 3))
	}
	// a bot may answer inside the webhook response (method: sendMessage); calls it makes to the API land in the outbox anyway
	var reply map[string]any
	msg := outMsg{T: time.Now(), From: unit, Via: "telegram (bot reply)", To: strconv.FormatInt(fromID, 10), Req: "POST " + m.Telegram.WebhookPath}
	if json.Unmarshal(body, &reply) == nil && reply["method"] != nil {
		p := map[string]string{}
		for k, v := range reply {
			switch t := v.(type) {
			case string:
				p[k] = t
			case map[string]any, []any:
				j, _ := json.Marshal(t)
				p[k] = string(j)
			}
		}
		_, msg.Text, msg.Links = describe("api.telegram.org", "", p)
		recordOut(msg)
	}
	return msg, nil
}

func botEntities(text string) []any {
	if !strings.HasPrefix(text, "/") {
		return nil
	}
	n := strings.IndexByte(text, ' ')
	if n < 0 {
		n = len(text)
	}
	return []any{map[string]any{"type": "bot_command", "offset": 0, "length": len([]rune(text[:n]))}}
}

// unitEnv reads one variable of a project's own settings (the bot's webhook secret).
func unitEnv(m *Manifest, key string) string {
	if key == "" {
		return ""
	}
	cur := filepath.Join(siteDir(m.Site), "current")
	if m.Kind == "system" {
		specs, _ := readSpecs(cur)
		for _, s := range specs {
			for _, e := range s.Env {
				if k, v, ok := strings.Cut(e, "="); ok && k == key {
					return v
				}
			}
		}
		for _, s := range specs { // or an env file mounted into a container (khodnama)
			for _, mt := range s.Mounts {
				if mt.File && !mt.Empty {
					if b, err := os.ReadFile(filepath.Join(cur, filepath.FromSlash(mt.Path))); err == nil {
						for _, e := range parseDotenv(string(b)) {
							if e.K == key {
								return e.V
							}
						}
					}
				}
			}
		}
		return ""
	}
	b, _ := os.ReadFile(filepath.Join(cur, "config", "app.env"))
	v := ""
	for _, e := range parseDotenv(string(b)) {
		if e.K == key {
			v = e.V
		}
	}
	return v
}
