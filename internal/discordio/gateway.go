package discordio

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/gateway"
	"github.com/gorilla/websocket"
)

// GatewayStop is why the bot stopped instead of reconnecting: starting it
// again unchanged would fail the same way, or log in to Discord over and
// over until Discord resets the token.
type GatewayStop struct {
	Reason string
	Err    error
}

func (s *GatewayStop) Error() string {
	if s.Err == nil {
		return s.Reason
	}
	return s.Reason + ": " + s.Err.Error()
}

func (s *GatewayStop) Unwrap() error { return s.Err }

// PermanentClose reports whether err is a gateway close Discord won't let the
// bot recover from, and why.
func PermanentClose(err error) (*GatewayStop, bool) {
	var ce *websocket.CloseError
	if !errors.As(err, &ce) {
		return nil, false
	}
	switch ce.Code {
	case gateway.CloseEventCodeAuthenticationFailed.Code:
		return &GatewayStop{Reason: "Discord rejected the bot token: reset it in the Developer Portal > your app > Bot, put the new one in .env, then start the bot", Err: err}, true
	case gateway.CloseEventCodeDisallowedIntent.Code:
		return &GatewayStop{Reason: "Discord refused the Message Content intent (discord_message_content: true): turn it on in the Developer Portal > your app > Bot > Privileged Gateway Intents, or set discord_message_content: false", Err: err}, true
	}
	if code := gateway.CloseEventCodeByCode(ce.Code); !code.Reconnect {
		return &GatewayStop{Reason: fmt.Sprintf("Discord closed the connection for good (%s)", code.Description), Err: err}, true
	}
	return nil, false
}

// CloseHandler handles the gateway giving up on reconnecting: it calls stop,
// with a *GatewayStop when starting again wouldn't help. Closes during
// shutdown (ctx done) are ignored.
func CloseHandler(ctx context.Context, stop func(error)) gateway.CloseHandlerFunc {
	return func(_ gateway.Gateway, err error, reconnect bool) {
		if reconnect || ctx.Err() != nil {
			return
		}
		if s, ok := PermanentClose(err); ok {
			stop(s)
			return
		}
		stop(fmt.Errorf("discord gateway closed and won't reconnect: %w", err))
	}
}

// LoginGuard counts logins (gateway identifies, each one a Ready event).
// Discord resets a bot's token after about 1,000 in a day, which a reconnect
// loop reaches in about an hour; resumed connections don't count. A loop that
// drops each connection before Ready isn't counted either (the v1.4.1 one
// reached Ready every time).
type LoginGuard struct {
	Max    int // logins allowed within Window
	Window time.Duration
	Now    func() time.Time

	mu     sync.Mutex
	logins []time.Time
}

// Login records a login and reports whether there have now been more than
// Max within Window.
func (g *LoginGuard) Login() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.Now()
	kept := g.logins[:0]
	for _, t := range g.logins {
		if now.Sub(t) < g.Window {
			kept = append(kept, t)
		}
	}
	g.logins = append(kept, now)
	return len(g.logins) > g.Max
}

// ReadyHandler counts each login with g and calls stop once there are too many.
func ReadyHandler(g *LoginGuard, stop func(error)) func(*events.Ready) {
	return func(*events.Ready) {
		if g.Login() {
			stop(&GatewayStop{Reason: fmt.Sprintf("logged in to Discord more than %d times within %v, so something keeps dropping the connection; stopping before Discord resets the token (check the log above for the cause)", g.Max, g.Window)})
		}
	}
}
