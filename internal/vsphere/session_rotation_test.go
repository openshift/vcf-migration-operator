package vsphere

import (
	"context"
	"testing"
)

func TestGetOrCreateRotation(t *testing.T) {
	ctx := context.Background()
	host, user, pass := startSimVC(t)
	t.Cleanup(func() { ClearSessions(ctx) })
	original := Params{Server: host, Datacenter: "DC0", Username: user, Password: pass, Insecure: true}
	first, err := GetOrCreate(ctx, original)
	if err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	for _, tt := range []struct {
		name   string
		change func(*Params)
	}{
		{"password", func(p *Params) { p.Password += "-rotated" }},
		{"TLS verification", func(p *Params) { p.Insecure = false }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			changed := original
			tt.change(&changed)
			got, err := GetOrCreate(ctx, changed)
			if err == nil && got == first {
				t.Fatal("GetOrCreate reused incompatible session")
			}
			// The original authenticated session remains usable by in-flight callers.
			if _, err := first.Client.SessionManager.UserSession(ctx); err != nil {
				t.Fatalf("UserSession: %v", err)
			}
		})
	}
	ClearSessions(ctx)
	sessionMu.Lock()
	defer sessionMu.Unlock()
	if len(sessionCache) != 0 {
		t.Fatal("ClearSessions retained sessions")
	}
}
