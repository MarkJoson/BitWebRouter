// mock-campus serves only synthetic portal and probe traffic inside the test VM.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
)

func main() {
	cert := flag.String("cert", "/tmp/campus-fixture/tls.crt", "test certificate")
	key := flag.String("key", "/tmp/campus-fixture/tls.key", "test key")
	flag.Parse()
	var mu sync.Mutex
	active := map[string]bool{"192.0.2.2": true, "192.0.2.1": true}
	emit := func(service, ip, event string) {
		mu.Lock()
		defer mu.Unlock()
		json.NewEncoder(os.Stdout).Encode(map[string]string{"service": service, "ip": ip, "event": event})
	}
	dnsHandler := dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		ip, _, _ := net.SplitHostPort(w.RemoteAddr().String())
		emit("dns", ip, "query")
		resp := new(dns.Msg)
		resp.SetReply(q)
		mu.Lock()
		verified := active[ip]
		mu.Unlock()
		if !verified || len(q.Question) != 1 {
			resp.Rcode = dns.RcodeRefused
		} else if q.Question[0].Qtype == dns.TypeA {
			resp.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 5}, A: net.ParseIP("198.51.100.12")}}
		}
		w.WriteMsg(resp)
	})
	for _, protocol := range []string{"udp", "tcp"} {
		go func() { log.Fatal(dns.ListenAndServe("192.0.2.1:53", protocol, dnsHandler)) }()
	}
	go func() {
		srv := http.Server{Addr: "192.0.2.1:8888", ReadHeaderTimeout: 3 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "CONNECT" || (r.Host != "198.51.100.12:443" && r.Host != "example.campus.test:443" && r.Host != "internet.campus.test:443") {
				http.Error(w, "fixture target only", 403)
				return
			}
			ip, _, _ := net.SplitHostPort(r.RemoteAddr)
			emit("node", ip, "connect")
			dial := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP("192.0.2.1")}, Timeout: time.Second}
			up, err := dial.Dial("tcp", "198.51.100.12:443")
			if err != nil {
				http.Error(w, "fixture unavailable", 502)
				return
			}
			defer up.Close()
			client, buf, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer client.Close()
			buf.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
			buf.Flush()
			go io.Copy(up, buf)
			io.Copy(client, up)
		})}
		log.Fatal(srv.ListenAndServe())
	}()
	go func() {
		conn, err := net.ListenPacket("udp4", "198.51.100.12:5454")
		if err != nil {
			log.Fatal(err)
		}
		var buf [32]byte
		for {
			n, from, err := conn.ReadFrom(buf[:])
			if err != nil {
				return
			}
			if strings.TrimSpace(string(buf[:n])) == "who" {
				ip, _, _ := net.SplitHostPort(from.String())
				conn.WriteTo([]byte(ip+"\n"), from)
			}
		}
	}()
	for _, target := range []struct{ IP, Name string }{{"198.51.100.10", "portal"}, {"198.51.100.11", "probe"}, {"198.51.100.12", "internet"}} {
		go func() {
			server := http.Server{Addr: target.IP + ":443", ReadHeaderTimeout: 3 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ip, _, _ := net.SplitHostPort(r.RemoteAddr)
				emit(target.Name, ip, r.Method)
				mu.Lock()
				verified := active[ip]
				mu.Unlock()
				switch target.Name {
				case "portal":
					if r.Method == http.MethodDelete {
						mu.Lock()
						delete(active, ip)
						mu.Unlock()
						w.WriteHeader(http.StatusNoContent)
						return
					}
					if r.Method == "POST" {
						if r.ParseForm() != nil || r.Form.Get("password") != "mock-fixture-secret" {
							http.Error(w, "fixture credentials rejected", 403)
							return
						}
						mu.Lock()
						active[ip] = true
						mu.Unlock()
						w.WriteHeader(http.StatusNoContent)
						return
					}
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
					fmt.Fprint(w, `<!doctype html><title>Mock campus</title><form method="post"><label>Fixture password<input name="password" type="password"></label><button>Sign in</button></form>`)
				case "probe":
					if verified {
						w.WriteHeader(http.StatusNoContent)
					} else {
						http.Redirect(w, r, "https://login.campus.test/auth", 302)
					}
				case "internet":
					if !verified {
						http.Error(w, "upstream authentication required", 403)
						return
					}
					if strings.HasPrefix(r.URL.Path, "/subscription/") {
						name := strings.TrimPrefix(r.URL.Path, "/subscription/")
						if name != "node-a" && name != "node-b" {
							http.NotFound(w, r)
							return
						}
						emit("subscription", ip, name)
						fmt.Fprintf(w, "proxies:\n  - {name: %s, type: http, server: 192.0.2.1, port: 8888}\n", name)
						return
					}
					fmt.Fprintln(w, strings.TrimSpace(ip))
				}
			})}
			log.Fatal(server.ListenAndServeTLS(*cert, *key))
		}()
	}
	select {}
}
