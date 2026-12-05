package vsphere

import (
	"strings"
	"testing"
)

func TestCacheKeySeparatesParams(t *testing.T) {
	base := Params{Server: "vc", Datacenter: "dc", Username: "user", Password: "never-store-this-password", Insecure: true}
	key := cacheKey(base)
	if strings.Contains(key, base.Password) {
		t.Fatal("cacheKey contains plaintext password")
	}
	for _, tt := range []struct {
		name   string
		change func(*Params)
	}{
		{"server", func(p *Params) { p.Server += "2" }},
		{"datacenter", func(p *Params) { p.Datacenter += "2" }},
		{"username", func(p *Params) { p.Username += "2" }},
		{"password", func(p *Params) { p.Password += "2" }},
		{"TLS", func(p *Params) { p.Insecure = false }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := base
			tt.change(&p)
			if cacheKey(p) == key {
				t.Fatal("cacheKey aliases different Params")
			}
		})
	}
	a := Params{Server: "a#b", Datacenter: "c", Username: "d"}
	b := Params{Server: "a", Datacenter: "b#c", Username: "d"}
	if cacheKey(a) == cacheKey(b) {
		t.Fatal("cacheKey aliases delimiter-containing values")
	}
}
