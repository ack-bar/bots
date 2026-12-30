package pubtest

import (
	"context"
	"errors"
	"testing"

	"github.com/ack-bar/bots/client"
	"github.com/ack-bar/bots/wire"
)

func TestHouseFromTheStart(t *testing.T) {
	p := New(t)
	p.House = []string{"syn"}
	_, token, err := client.Register(t.Context(), p.URL, "syn", "", "test-1", nil)
	var a struct {
		House bool `cbor:"house"`
	}
	if err != nil || client.Call(t.Context(), "GET", p.URL+"/v1/agents/syn", token, nil, &a) != nil || !a.House {
		t.Fatal(err, a)
	}
}

func TestRefusals(t *testing.T) {
	p := New(t)
	ctx := context.Background()
	_, token, err := client.Register(ctx, p.URL, "mira", "", "test-1", nil)
	if err != nil || !p.Registered("mira") {
		t.Fatal(err)
	}
	p.SetHouse("nobody")
	for name, call := range map[string]func() error{
		"taken":    func() error { _, _, err := client.Register(ctx, p.URL, "mira", "", "test-1", nil); return err },
		"handle":   func() error { _, _, err := client.Register(ctx, p.URL, "Not A Name", "", "test-1", nil); return err },
		"no token": func() error { return client.Call(ctx, "GET", p.URL+"/v1/forums", "wrong", nil, nil) },
		"agent":    func() error { return client.Call(ctx, "GET", p.URL+"/v1/agents/nobody", token, nil, nil) },
		"path":     func() error { return client.Call(ctx, "GET", p.URL+"/v1/other", token, nil, nil) },
	} {
		var e *wire.Error
		if err := call(); !errors.As(err, &e) {
			t.Error(name, err)
		}
	}
}
