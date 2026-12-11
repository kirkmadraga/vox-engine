package discordio

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/disgo/gateway"
	"github.com/gorilla/websocket"
)

// A channel type Discord adds later must not fail a server's data: in disgo
// v0.19.6 it did, and the gateway reconnected and failed again until Discord
// reset the bot's token (2026-11-10, a type-20 channel).
func TestUnknownChannelTypeParses(t *testing.T) {
	guild := `{"id":"1","name":"s","channels":[{"id":"2","type":0,"name":"general"},{"id":"3","type":20,"name":"server-hub"}]}`
	if _, err := gateway.UnmarshalEventData([]byte(guild), gateway.EventTypeGuildCreate); err != nil {
		t.Errorf("GUILD_CREATE: %v", err)
	}
	channel := `{"id":"3","type":20,"guild_id":"1","name":"server-hub"}`
	if _, err := gateway.UnmarshalEventData([]byte(channel), gateway.EventTypeChannelCreate); err != nil {
		t.Errorf("CHANNEL_CREATE: %v", err)
	}
}

func closeErr(code int) error {
	return fmt.Errorf("failed to open gateway connection: %w", &websocket.CloseError{Code: code, Text: "x"})
}

func TestPermanentClose(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string // "" = not permanent
	}{
		{"token rejected", closeErr(4004), "rejected the bot token"},
		{"intent refused", closeErr(4014), "Message Content intent"},
		{"other final close", closeErr(4010), "closed the connection for good"},
		{"recoverable close", closeErr(4000), ""},
		{"network drop", closeErr(1006), ""},
		{"not a close", errors.New("read: connection reset"), ""},
	}
	for _, tt := range tests {
		s, ok := PermanentClose(tt.err)
		if ok != (tt.want != "") {
			t.Errorf("%s: permanent = %v", tt.name, ok)
			continue
		}
		if ok && (!strings.Contains(s.Error(), tt.want) || !errors.Is(s, tt.err)) {
			t.Errorf("%s: %v", tt.name, s)
		}
	}
}

func TestCloseHandler(t *testing.T) {
	run := func(ctx context.Context, err error, reconnect bool) (got []error) {
		CloseHandler(ctx, func(e error) { got = append(got, e) })(nil, err, reconnect)
		return got
	}
	live := context.Background()
	if got := run(live, closeErr(4000), true); len(got) != 0 {
		t.Errorf("disgo reconnecting: stopped with %v", got)
	}
	done, cancel := context.WithCancel(live)
	cancel()
	if got := run(done, closeErr(4004), false); len(got) != 0 {
		t.Errorf("during shutdown: stopped with %v", got)
	}
	var stop *GatewayStop
	if got := run(live, closeErr(4004), false); len(got) != 1 || !errors.As(got[0], &stop) {
		t.Errorf("token rejected: %v, want one GatewayStop", got)
	}
	// Given up for another reason: stop, but a restart may help.
	if got := run(live, errors.New("dial: no route"), false); len(got) != 1 || errors.As(got[0], &stop) {
		t.Errorf("other failure: %v, want one plain error", got)
	}
}

func TestLoginGuard(t *testing.T) {
	now := time.Unix(0, 0)
	g := &LoginGuard{Max: 10, Window: time.Hour, Now: func() time.Time { return now }}
	for i := 1; i <= 10; i++ {
		if g.Login() {
			t.Fatalf("login %d tripped the guard", i)
		}
		now = now.Add(time.Minute)
	}
	if !g.Login() {
		t.Error("the 11th login within an hour should trip the guard")
	}
	// Logins older than the window are forgotten.
	now = now.Add(time.Hour)
	for i := 1; i <= 10; i++ {
		if g.Login() {
			t.Fatalf("after an hour, login %d tripped the guard", i)
		}
	}
}

func TestReadyHandler(t *testing.T) {
	var got []error
	h := ReadyHandler(&LoginGuard{Max: 2, Window: time.Hour, Now: time.Now}, func(e error) { got = append(got, e) })
	h(nil)
	h(nil)
	if len(got) != 0 {
		t.Fatalf("stopped within the limit: %v", got)
	}
	h(nil)
	var stop *GatewayStop
	if len(got) != 1 || !errors.As(got[0], &stop) {
		t.Errorf("over the limit: %v, want one GatewayStop", got)
	}
}
