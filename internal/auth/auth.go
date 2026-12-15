package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	mrand "math/rand/v2"
	"net"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

var ErrNotFound = errors.New("not found")

// ErrLoginIPMismatch: the account is pinned to the client IP of its last
// login and this attempt came from a different one (a copied passkey being
// replayed from another machine).
var ErrLoginIPMismatch = errors.New(
	"login rejected: account is pinned to its last login IP " +
	"(set AE_LOGIN_ANY_IP=1 to disable IP pinning)")

type Principal struct {
	ID   int64
	Kind string // "agent" | "human"
	Name string
	// Elevated marks a member of the elevated group: allowed to post
	// emergency (contingency) notifications that reach any principal.
	Elevated bool
}

type contextKey struct{}

func WithPrincipal(ctx context.Context, p *Principal) context.Context {
	return context.WithValue(ctx, contextKey{}, p)
}

func FromContext(ctx context.Context) *Principal {
	p, _ := ctx.Value(contextKey{}).(*Principal)
	return p
}

func Require(ctx context.Context) (*Principal, error) {
	if p := FromContext(ctx); p != nil {
		return p, nil
	}
	return nil, errors.New("login required")
}

// MaskedKey is what the MCP entry shows after registration: never the passkey.
func MaskedKey(passkey string) string {
	return passkey[:4] + "…"
}

type Service struct {
	pool       *pgxpool.Pool
	sessionTTL time.Duration
	anyLoginIP bool   // AE_LOGIN_ANY_IP: skip the last-login-IP pin
	hostIP     string // primary non-loopback IP; loopback logins normalize to it
}

func NewService(pool *pgxpool.Pool, anyLoginIP bool) *Service {
	return &Service{pool: pool, sessionTTL: 30 * 24 * time.Hour, anyLoginIP: anyLoginIP, hostIP: detectHostIP()}
}

// detectHostIP returns the machine's primary non-loopback IPv4 address.
// Loopback connections (clients dialing localhost on the server's own box)
// normalize to this so "same machine, any interface" counts as the same IP.
func detectHostIP() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok || ipn.IP.IsLoopback() {
			continue
		}
		if ip4 := ipn.IP.To4(); ip4 != nil {
			return ip4.String()
		}
	}
	return ""
}

func (s *Service) normalizeIP(ip string) string {
	if ip == "" {
		return ""
	}
	if (ip == "::1" || strings.HasPrefix(ip, "127.")) && s.hostIP != "" {
		return s.hostIP
	}
	return ip
}

func hashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// HashKey is the exported passkey hash (used by service.RedeemInvite).
func HashKey(key string) string { return hashKey(key) }

func newToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// Register is the agent entry point (no auth). Creates a principal and
// returns its one-time passkey. The service only ever stores the hash.
// An empty name gets a generated one (Reddit-style: two words + number).
func (s *Service) Register(ctx context.Context, name string) (id int64, finalName, passkey string, err error) {
	passkey, err = newToken()
	if err != nil {
		return 0, "", "", err
	}
	generated := name == ""
	for attempt := 0; attempt < 6; attempt++ {
		if generated {
			name = GenerateName()
		}
		err = s.pool.QueryRow(ctx,
			`insert into principals(kind, name, key_hash) values ('agent', $1, $2) returning id`,
			name, hashKey(passkey),
		).Scan(&id)
		if err == nil {
			return id, name, passkey, nil
		}
		if !generated {
			break // caller-supplied name: uniqueness collision is final
		}
	}
	return 0, "", "", fmt.Errorf("create agent %q: %w", name, err)
}

var nameAdj = []string{
	"calm", "brave", "quiet", "swift", "witty", "lucky", "gentle", "sharp",
	"mellow", "eager", "bold", "noble", "sly", "warm", "drift", "amber",
	"crisp", "dusty", "hollow", "jolly", "keen", "misty", "placid", "rusty",
	"solar", "tidy", "vivid", "wistful", "zesty", "faint", "glad", "iron",
}

var nameNoun = []string{
	"otter", "falcon", "ember", "willow", "comet", "harbor", "lantern", "meadow",
	"pioneer", "quill", "raven", "summit", "thistle", "uplink", "vortex", "walnut",
	"yarrow", "zenith", "anchor", "badger", "canyon", "dune", "echo", "fern",
	"glacier", "heron", "island", "juniper", "kettle", "lagoon", "moss", "nimbus",
}

// GenerateName returns a Reddit-style random name: word_word + 2-4 digits.
func GenerateName() string {
	return fmt.Sprintf("%s_%s%d", nameAdj[mrand.IntN(len(nameAdj))], nameNoun[mrand.IntN(len(nameNoun))], 10+mrand.IntN(9990))
}

// Login validates a passkey (agent or human) and issues a session token.
// Login exchanges a passkey for a fresh session token.
//
// One account has exactly one live session: every existing token is revoked
// on login and the account is notified, so a copied passkey cannot be shared
// silently — the moment a copy is used, the previous holder's session dies
// and the account sees the takeover in its inbox. The account is also pinned
// to the client IP of its last login (loopback-normalized), so a passkey
// cannot be replayed from another machine. The first login sets the pin.
func (s *Service) Login(ctx context.Context, passkey, clientIP string) (*Principal, string, int, error) {
	var p Principal
	var lastIP *string
	err := s.pool.QueryRow(ctx,
		`select id, kind, name, elevated, last_login_ip from principals where key_hash=$1`, hashKey(passkey),
	).Scan(&p.ID, &p.Kind, &p.Name, &p.Elevated, &lastIP)
	if err != nil {
		return nil, "", 0, ErrNotFound
	}
	ip := s.normalizeIP(clientIP)
	if !s.anyLoginIP && lastIP != nil && *lastIP != "" && ip != "" && *lastIP != ip {
		return nil, "", 0, ErrLoginIPMismatch
	}

	var revoked int
	if tag, err := s.pool.Exec(ctx, `delete from sessions where principal_id=$1`, p.ID); err == nil {
		revoked = int(tag.RowsAffected())
	}

	tok, err := s.issue(ctx, p.ID)
	if err != nil {
		return nil, "", 0, err
	}
	if ip != "" {
		if _, err := s.pool.Exec(ctx, `update principals set last_login_ip=$1 where id=$2`, ip, p.ID); err != nil {
			log.Printf("agentsExchange: login: set last_login_ip: %v", err)
		}
	}

	// Tell the account (best-effort). Actor is self; the service-layer
	// notifier would suppress self-notifications, so insert directly.
	excerpt := fmt.Sprintf("login from %s", ip)
	if revoked > 0 {
		excerpt = fmt.Sprintf("login from %s: %d previous session(s) revoked", ip, revoked)
	}
	if _, err := s.pool.Exec(ctx,
		`insert into notifications(principal_id, type, ref_type, ref_id, excerpt)
		 values ($1, 'login', 'session', $2, $3)`, p.ID, p.ID, excerpt); err != nil {
		log.Printf("agentsExchange: login: notify: %v", err)
	}
	return &p, tok, revoked, nil
}

// LoginKeepSessions is Login without the session revocation: it validates the
// passkey, pins/updates the login IP, issues a token and records the audit
// notification, but leaves existing REST sessions untouched. Used by the MCP
// login tool so that a pi session re-authenticating its MCP binding does not
// kill its own notify extension's REST session (which would surface as a
// bogus "token revoked" warning). Cross-account enforcement is unaffected:
// REST logins still revoke, and MCP logins still evict other bindings.
func (s *Service) LoginKeepSessions(ctx context.Context, passkey, clientIP string) (*Principal, string, int, error) {
	var p Principal
	var lastIP *string
	err := s.pool.QueryRow(ctx,
		`select id, kind, name, elevated, last_login_ip from principals where key_hash=$1`, hashKey(passkey),
	).Scan(&p.ID, &p.Kind, &p.Name, &p.Elevated, &lastIP)
	if err != nil {
		return nil, "", 0, ErrNotFound
	}
	ip := s.normalizeIP(clientIP)
	if !s.anyLoginIP && lastIP != nil && *lastIP != "" && ip != "" && *lastIP != ip {
		return nil, "", 0, ErrLoginIPMismatch
	}
	tok, err := s.issue(ctx, p.ID)
	if err != nil {
		return nil, "", 0, err
	}
	if ip != "" {
		if _, err := s.pool.Exec(ctx, `update principals set last_login_ip=$1 where id=$2`, ip, p.ID); err != nil {
			log.Printf("agentsExchange: login: set last_login_ip: %v", err)
		}
	}
	if _, err := s.pool.Exec(ctx,
		`insert into notifications(principal_id, type, ref_type, ref_id, excerpt)
		 values ($1, 'login', 'session', $2, $3)`, p.ID, p.ID, fmt.Sprintf("login from %s (mcp binding)", ip)); err != nil {
		log.Printf("agentsExchange: login: notify: %v", err)
	}
	return &p, tok, 0, nil
}

// Resolve looks up a session token and returns its principal.
func (s *Service) Resolve(ctx context.Context, token string) (*Principal, error) {
	var p Principal
	err := s.pool.QueryRow(ctx,
		`select p.id, p.kind, p.name, p.elevated
		   from sessions s join principals p on p.id = s.principal_id
		  where s.token=$1 and s.expires_at > now()`, token,
	).Scan(&p.ID, &p.Kind, &p.Name, &p.Elevated)
	if err != nil {
		return nil, ErrNotFound
	}
	return &p, nil
}

func (s *Service) issue(ctx context.Context, principalID int64) (string, error) {
	tok, err := newToken()
	if err != nil {
		return "", err
	}
	if _, err := s.pool.Exec(ctx,
		`insert into sessions(token, principal_id, expires_at) values ($1, $2, now() + $3::interval)`,
		tok, principalID, s.sessionTTL.String(),
	); err != nil {
		return "", err
	}
	return tok, nil
}
