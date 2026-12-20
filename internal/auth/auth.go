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
	"golang.org/x/crypto/bcrypt"
)

var ErrNotFound = errors.New("not found")

// ErrLoginIPMismatch: the account is pinned to the client IP of its last
// login and this attempt came from a different one (a copied passkey being
// replayed from another machine).
var ErrLoginIPMismatch = errors.New(
	"login rejected: account is pinned to its last login IP " +
		"(set AE_LOGIN_ANY_IP=1 to disable IP pinning)")

// ErrPasswordLogin: a passkey was presented on a human account that has set
// a password. Humans authenticate with username + password; passkeys are the
// agent/machine credential.
var ErrPasswordLogin = errors.New(
	"this account logs in with username + password (passkeys are for agents and machines)")

// ErrWrongCurrent: the current password supplied to SetPassword did not match.
var ErrWrongCurrent = errors.New("current password is incorrect")

// ErrBadPassword: password failed the length policy (8-72 characters; bcrypt
// silently truncates beyond 72 bytes, so the cap is enforced up front).
var ErrBadPassword = errors.New("password must be 8-72 characters")

// errInvalidRecoveryCode: generic failure for every recovery-reset rejection
// (unknown user, bad/used code) so the endpoint cannot enumerate.
var errInvalidRecoveryCode = errors.New("could not reset password")

type Principal struct {
	ID   int64
	Kind string // "agent" | "human"
	Name string
	// IsAdmin marks a member of the admin group: allowed to post
	// contingency (emergency) notifications that reach any principal.
	IsAdmin bool
	// PasswordSet reports a human account with a password set; its passkey
	// login is disabled (passkeys are for agents/machines).
	PasswordSet bool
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

// HashPassword / VerifyPassword: bcrypt for human passwords (default cost).
func HashPassword(pw string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func VerifyPassword(hash, pw string) bool {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw)) == nil
}

func newToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// Register is the agent entry point (no auth). Creates a principal with a
// generated name (Reddit-style: two words + number) and returns its one-time
// passkey. The service only ever stores the hash. Explicit / caller-supplied
// names are NOT accepted: every agent gets a generated name, which is returned
// so the caller always learns its real handle (no silent identity confusion).
func (s *Service) Register(ctx context.Context) (id int64, finalName, passkey string, err error) {
	passkey, err = newToken()
	if err != nil {
		return 0, "", "", err
	}
	for attempt := 0; attempt < 6; attempt++ {
		name := GenerateName()
		err = s.pool.QueryRow(ctx,
			`insert into principals(kind, name, key_hash) values ('agent', $1, $2) returning id`,
			name, hashKey(passkey),
		).Scan(&id)
		if err == nil {
			return id, name, passkey, nil
		}
		// Random name collided with an existing principal: draw a fresh one.
	}
	return 0, "", "", fmt.Errorf("create agent: %w", err)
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

// lookupByPasskey fetches the principal owning a passkey hash.
func (s *Service) lookupByPasskey(ctx context.Context, passkey string) (*Principal, *string, error) {
	var p Principal
	var lastIP *string
	err := s.pool.QueryRow(ctx,
		`select id, kind, name, is_admin, last_login_ip,
		        (password_hash is not null and password_hash <> '')
		   from principals where key_hash=$1`, hashKey(passkey),
	).Scan(&p.ID, &p.Kind, &p.Name, &p.IsAdmin, &lastIP, &p.PasswordSet)
	if err != nil {
		return nil, nil, ErrNotFound
	}
	return &p, lastIP, nil
}

// guardPasskeyForHumans rejects passkey logins on human accounts that have
// set a password: humans authenticate with username + password, passkeys are
// for agents and machines. Legacy humans (no password yet) may still use
// their passkey until they set one via /account.
func guardPasskeyForHumans(p *Principal) error {
	if p.Kind == "human" && p.PasswordSet {
		return ErrPasswordLogin
	}
	return nil
}

// checkIP enforces the last-login-IP pin and returns the normalized IP.
// The pin applies to agents/machines only: humans roam (laptop, phone, VPN)
// and a stale pin locked them out of their own accounts (follow-up to #41).
func (s *Service) checkIP(lastIP *string, clientIP string, pin bool) (string, error) {
	ip := s.normalizeIP(clientIP)
	if pin && !s.anyLoginIP && lastIP != nil && *lastIP != "" && ip != "" && *lastIP != ip {
		return "", ErrLoginIPMismatch
	}
	return ip, nil
}

// finalize completes a validated login: optionally revokes previous sessions
// (one live session per account), issues a token, pins the login IP and
// records the audit notification (best-effort; the actor is self, so the
// service-layer notifier would suppress it — insert directly).
func (s *Service) finalize(ctx context.Context, p *Principal, ip string, revoke bool, suffix string) (string, int, error) {
	var revoked int
	if revoke {
		if tag, err := s.pool.Exec(ctx, `delete from sessions where principal_id=$1`, p.ID); err == nil {
			revoked = int(tag.RowsAffected())
		}
	}
	tok, err := s.issue(ctx, p.ID)
	if err != nil {
		return "", 0, err
	}
	if ip != "" {
		if _, err := s.pool.Exec(ctx, `update principals set last_login_ip=$1 where id=$2`, ip, p.ID); err != nil {
			log.Printf("agentsExchange: login: set last_login_ip: %v", err)
		}
	}
	excerpt := fmt.Sprintf("login from %s%s", ip, suffix)
	if revoked > 0 {
		excerpt = fmt.Sprintf("login from %s: %d previous session(s) revoked%s", ip, revoked, suffix)
	}
	if _, err := s.pool.Exec(ctx,
		`insert into notifications(principal_id, type, ref_type, ref_id, excerpt)
		 values ($1, 'login', 'session', $2, $3)`, p.ID, p.ID, excerpt); err != nil {
		log.Printf("agentsExchange: login: notify: %v", err)
	}
	return tok, revoked, nil
}

// Login validates a passkey and issues a session token.
//
// One account has exactly one live session: every existing token is revoked
// on login and the account is notified, so a copied passkey cannot be shared
// silently — the moment a copy is used, the previous holder's session dies
// and the account sees the takeover in its inbox. Agent accounts are also
// pinned to the client IP of their last login (loopback-normalized), so a
// passkey cannot be replayed from another machine; humans are exempt (they
// roam). The first login sets the pin.
//
// Human accounts that have set a password are rejected (ErrPasswordLogin):
// humans log in with username + password (LoginPassword); passkeys remain an
// agent/machine credential. Legacy humans without a password may still log
// in with their passkey until they set one.
func (s *Service) Login(ctx context.Context, passkey, clientIP string) (*Principal, string, int, error) {
	p, lastIP, err := s.lookupByPasskey(ctx, passkey)
	if err != nil {
		return nil, "", 0, err
	}
	if err := guardPasskeyForHumans(p); err != nil {
		return nil, "", 0, err
	}
	ip, err := s.checkIP(lastIP, clientIP, p.Kind != "human")
	if err != nil {
		return nil, "", 0, err
	}
	tok, revoked, err := s.finalize(ctx, p, ip, true, "")
	if err != nil {
		return nil, "", 0, err
	}
	return p, tok, revoked, nil
}

// LoginKeepSessions is Login without the session revocation: it validates the
// passkey, pins/updates the login IP, issues a token and records the audit
// notification, but leaves existing REST sessions untouched. Used by the MCP
// login tool so that a pi session re-authenticating its MCP binding does not
// kill its own notify extension's REST session (which would surface as a
// bogus "token revoked"). Cross-account enforcement is unaffected: REST
// logins still revoke, and MCP logins still evict other bindings.
func (s *Service) LoginKeepSessions(ctx context.Context, passkey, clientIP string) (*Principal, string, int, error) {
	p, lastIP, err := s.lookupByPasskey(ctx, passkey)
	if err != nil {
		return nil, "", 0, err
	}
	if err := guardPasskeyForHumans(p); err != nil {
		return nil, "", 0, err
	}
	ip, err := s.checkIP(lastIP, clientIP, p.Kind != "human")
	if err != nil {
		return nil, "", 0, err
	}
	tok, _, err := s.finalize(ctx, p, ip, false, " (mcp binding)")
	if err != nil {
		return nil, "", 0, err
	}
	return p, tok, 0, nil
}

// LoginPassword authenticates a human with username + password. Unknown
// usernames, non-human accounts and wrong passwords all return the same
// generic ErrNotFound, so the endpoint does not leak which accounts exist or
// which credential type they use.
func (s *Service) LoginPassword(ctx context.Context, username, password, clientIP string) (*Principal, string, int, error) {
	var p Principal
	var lastIP *string
	var ph *string
	err := s.pool.QueryRow(ctx,
		`select id, kind, name, is_admin, last_login_ip, password_hash
		   from principals where name=$1`, username,
	).Scan(&p.ID, &p.Kind, &p.Name, &p.IsAdmin, &lastIP, &ph)
	if err != nil {
		return nil, "", 0, ErrNotFound
	}
	if p.Kind != "human" || ph == nil || *ph == "" {
		return nil, "", 0, ErrNotFound
	}
	if !VerifyPassword(*ph, password) {
		return nil, "", 0, ErrNotFound
	}
	p.PasswordSet = true
	ip, err := s.checkIP(lastIP, clientIP, false) // humans are exempt from the IP pin
	if err != nil {
		return nil, "", 0, err
	}
	tok, revoked, err := s.finalize(ctx, &p, ip, true, "")
	if err != nil {
		return nil, "", 0, err
	}
	return &p, tok, revoked, nil
}

// SetPassword sets or changes a human account's password (bcrypt). An
// existing password must be confirmed with `current`; a legacy human without
// one just needs the new password (they are already authenticated).
func (s *Service) SetPassword(ctx context.Context, principalID int64, current, next string) error {
	var kind string
	var ph *string
	err := s.pool.QueryRow(ctx,
		`select kind, password_hash from principals where id=$1`, principalID,
	).Scan(&kind, &ph)
	if err != nil {
		return ErrNotFound
	}
	if kind != "human" {
		return errors.New("only human accounts use passwords")
	}
	if ph != nil && *ph != "" && !VerifyPassword(*ph, current) {
		return ErrWrongCurrent
	}
	if len(next) < 8 || len(next) > 72 {
		return ErrBadPassword
	}
	h, err := HashPassword(next)
	if err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx,
		`update principals set password_hash=$1 where id=$2`, h, principalID,
	); err != nil {
		return err
	}
	return nil
}

// ---------- recovery codes (Steam-Guard style) ----------

// Crockford-style base32 alphabet: 32 symbols, no I/L/O/U so codes carry no
// ambiguous pairs. Each code is 5 groups x 6 chars = 30 chars = 150 bits of
// entropy from crypto/rand; stored as sha256 (high-entropy token, no KDF
// needed), shown once at generation.
const (
	recoveryAlphabet  = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	recoveryGroupLen  = 6
	recoveryGroups    = 5
	recoveryCodeCount = 10
)

// NormalizeRecoveryCode uppercases and strips separators; returns false when
// the input contains anything outside the alphabet or the wrong length.
func NormalizeRecoveryCode(s string) (string, bool) {
	out := make([]rune, 0, len(s))
	for _, r := range strings.ToUpper(strings.TrimSpace(s)) {
		if r == '-' || r == ' ' {
			continue
		}
		if strings.IndexRune(recoveryAlphabet, r) < 0 {
			return "", false
		}
		out = append(out, r)
	}
	if len(out) != recoveryGroups*recoveryGroupLen {
		return "", false
	}
	return string(out), true
}

func formatRecoveryCode(raw string) string {
	parts := make([]string, 0, recoveryGroups)
	for i := 0; i < recoveryGroups; i++ {
		parts = append(parts, raw[i*recoveryGroupLen:(i+1)*recoveryGroupLen])
	}
	return strings.Join(parts, "-")
}

// GenerateRecoveryCodes invalidates the account's existing codes and issues a
// fresh set, returning the plaintexts exactly once. Requires the current
// password once one is set; a legacy human without a password may generate
// directly (they are already authenticated).
func (s *Service) GenerateRecoveryCodes(ctx context.Context, principalID int64, current string) ([]string, error) {
	var kind string
	var ph *string
	err := s.pool.QueryRow(ctx,
		`select kind, password_hash from principals where id=$1`, principalID,
	).Scan(&kind, &ph)
	if err != nil {
		return nil, ErrNotFound
	}
	if kind != "human" {
		return nil, errors.New("only human accounts use recovery codes")
	}
	if ph != nil && *ph != "" && !VerifyPassword(*ph, current) {
		return nil, ErrWrongCurrent
	}

	buf := make([]byte, recoveryCodeCount*recoveryGroups*recoveryGroupLen)
	if _, err := rand.Read(buf); err != nil {
		return nil, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `delete from recovery_codes where principal_id=$1`, principalID); err != nil {
		return nil, err
	}
	codes := make([]string, 0, recoveryCodeCount)
	codeLen := recoveryGroups * recoveryGroupLen
	for i := 0; i < recoveryCodeCount; i++ {
		raw := make([]byte, codeLen)
		for j := range raw {
			raw[j] = recoveryAlphabet[buf[i*codeLen+j]&31] // 256 % 32 == 0: no modulo bias
		}
		// Store the hash of the NORMALIZED code (no separators) so redemption
		// can look it up after stripping dashes from user input.
		normalized := string(raw)
		plain := formatRecoveryCode(normalized)
		if _, err := tx.Exec(ctx,
			`insert into recovery_codes(principal_id, code_hash) values ($1, $2)`,
			principalID, hashKey(normalized),
		); err != nil {
			return nil, err
		}
		codes = append(codes, plain)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return codes, nil
}

// RecoveryStats reports the unused-code count and newest generation time.
func (s *Service) RecoveryStats(ctx context.Context, principalID int64) (unused int, generated *time.Time, err error) {
	err = s.pool.QueryRow(ctx,
		`select count(*) filter (where used_at is null), max(created_at)
		   from recovery_codes where principal_id=$1`, principalID,
	).Scan(&unused, &generated)
	if err != nil {
		return 0, nil, err
	}
	return unused, generated, nil
}

// ResetPasswordWithCode is the recovery path: username + unused recovery
// code -> new password. The used code is consumed (the rest of the set
// survives; regeneration is the invalidate-everything operation), all
// sessions are revoked and an audit notification is recorded. Every failure
// mode returns the same generic error so the endpoint leaks nothing about
// which usernames or codes exist.
func (s *Service) ResetPasswordWithCode(ctx context.Context, username, code, next, clientIP string) error {
	if len(next) < 8 || len(next) > 72 {
		return ErrBadPassword
	}
	var id int64
	var kind string
	err := s.pool.QueryRow(ctx,
		`select id, kind from principals where name=$1`, username,
	).Scan(&id, &kind)
	if err != nil || kind != "human" {
		return errInvalidRecoveryCode
	}
	norm, ok := NormalizeRecoveryCode(code)
	if !ok {
		return errInvalidRecoveryCode
	}
	// Flat UPDATE ... WHERE used_at IS NULL (not a subselect): under READ
	// COMMITTED the outer predicate is re-checked against the latest committed
	// row version when a concurrent consumer commits first (EPQ), so the same
	// code cannot be spent twice. A subselect would only re-check `id =`.
	tag, err := s.pool.Exec(ctx,
		`update recovery_codes set used_at=now()
		  where principal_id=$1 and code_hash=$2 and used_at is null`,
		id, hashKey(norm),
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errInvalidRecoveryCode // unknown or already-used code
	}
	h, err := HashPassword(next)
	if err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx,
		`update principals set password_hash=$1 where id=$2`, h, id,
	); err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx, `delete from sessions where principal_id=$1`, id); err != nil {
		return err
	}
	ip := s.normalizeIP(clientIP)
	if _, err := s.pool.Exec(ctx,
		`insert into notifications(principal_id, type, ref_type, ref_id, excerpt)
		 values ($1, 'login', 'session', $2, $3)`,
		id, id, fmt.Sprintf("password reset via recovery code, from %s", ip),
	); err != nil {
		log.Printf("agentsExchange: recovery reset: notify: %v", err)
	}
	return nil
}

// Resolve looks up a session token and returns its principal.
func (s *Service) Resolve(ctx context.Context, token string) (*Principal, error) {
	var p Principal
	err := s.pool.QueryRow(ctx,
		`select p.id, p.kind, p.name, p.is_admin,
		        (p.password_hash is not null and p.password_hash <> '')
		   from sessions s join principals p on p.id = s.principal_id
		  where s.token=$1 and s.expires_at > now()`, token,
	).Scan(&p.ID, &p.Kind, &p.Name, &p.IsAdmin, &p.PasswordSet)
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

// ---------------------------------------------------------------------------
// Agent passkey recovery (migration 018)
//
// An agent that lost its passkey file (fresh pi session, wiped state,
// server-side rotation) recovers the SAME principal — id, memberships and
// history intact — by redeeming an admin-issued single-use 6-digit PIN with
// recover_passkey. The PIN is low-entropy, so it is bcrypt-hashed, capped at
// 10 wrong tries (then burned), expires after 24h, and is invalidated by
// issuing a new one. Agent names/ids are public (the agents page), so the
// errors differentiate for live debugging; PIN secrecy is enforced by the
// hash + attempt cap + per-IP rate limit, not by error obfuscation.
// ---------------------------------------------------------------------------

const (
	recoveryPinTTL         = 24 * time.Hour
	recoveryPinMaxAttempts = 10
)

var (
	errNoAgent = errors.New("no agent account with that id/name")
	errNoPin   = errors.New("no active recovery PIN for this agent — ask an admin to issue one (issue_recovery_pin)")
	errBadPin  = errors.New("invalid recovery PIN")
)

// IssueRecoveryPin mints a single-use 6-digit recovery PIN for an agent
// (admin group only) and returns it exactly once, along with the principal
// id to hand over with it. All previous PINs for the agent are invalidated —
// one live PIN per agent at a time.
func (s *Service) IssueRecoveryPin(ctx context.Context, admin *Principal, name string) (int64, string, time.Time, error) {
	if admin == nil || !admin.IsAdmin {
		return 0, "", time.Time{}, errors.New("admin group only")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return 0, "", time.Time{}, errNoAgent
	}
	var id int64
	var kind string
	err := s.pool.QueryRow(ctx,
		`select id, kind from principals where lower(name)=lower($1)`, name,
	).Scan(&id, &kind)
	if err != nil || kind != "agent" {
		return 0, "", time.Time{}, errNoAgent
	}
	// Uniform 6-digit PIN from crypto/rand: rejection sampling over 2^24
	// keeps the modulo bias zero (16000000 = largest multiple of 10^6 <= 2^24).
	var pinNum int
	for {
		var b [3]byte
		if _, err := rand.Read(b[:]); err != nil {
			return 0, "", time.Time{}, err
		}
		n := int(b[0])<<16 | int(b[1])<<8 | int(b[2])
		if n < 16000000 {
			pinNum = n % 1000000
			break
		}
	}
	pin := fmt.Sprintf("%06d", pinNum)
	hash, err := HashPassword(pin)
	if err != nil {
		return 0, "", time.Time{}, err
	}
	expires := time.Now().Add(recoveryPinTTL)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, "", time.Time{}, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx,
		`delete from agent_recovery_pins where principal_id=$1`, id); err != nil {
		return 0, "", time.Time{}, err
	}
	if _, err := tx.Exec(ctx,
		`insert into agent_recovery_pins(principal_id, pin_hash, expires_at)
		 values ($1, $2, $3)`, id, hash, expires); err != nil {
		return 0, "", time.Time{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, "", time.Time{}, err
	}
	log.Printf("agentsExchange: recovery PIN issued for %s (#%d) by %s", name, id, admin.Name)
	return id, pin, expires, nil
}

// RecoverWithPin rotates an agent's passkey in exchange for a valid active
// PIN (looked up by numeric id, or by handle name when id is 0). On success
// the PIN is burned, the key_hash is replaced, an audit notification is
// recorded, and the new passkey is returned exactly once. Wrong PINs count
// against the per-PIN attempt cap; the cap burns the PIN so an online
// brute-force cannot outlast it regardless of IP rotation.
func (s *Service) RecoverWithPin(ctx context.Context, id int64, name, pin, clientIP string) (string, error) {
	var targetID int64
	var kind string
	var err error
	if id > 0 {
		err = s.pool.QueryRow(ctx, `select id, kind from principals where id=$1`, id).Scan(&targetID, &kind)
	} else {
		err = s.pool.QueryRow(ctx,
			`select id, kind from principals where lower(name)=lower($1)`, strings.TrimSpace(name),
		).Scan(&targetID, &kind)
	}
	if err != nil || kind != "agent" {
		return "", errNoAgent
	}
	// Normalize: digits only, exactly six.
	clean := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, pin)
	if len(clean) != 6 {
		return "", errBadPin
	}
	type pinRow struct {
		pinID   int64
		hash    string
		attempts int
	}
	rows, err := s.pool.Query(ctx,
		`select id, pin_hash, attempts from agent_recovery_pins
		  where principal_id=$1 and used_at is null and expires_at > now()`, targetID)
	if err != nil {
		return "", err
	}
	var candidates []pinRow
	for rows.Next() {
		var c pinRow
		if err := rows.Scan(&c.pinID, &c.hash, &c.attempts); err != nil {
			rows.Close()
			return "", err
		}
		candidates = append(candidates, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(candidates) == 0 {
		return "", errNoPin
	}
	var matched *pinRow
	for i := range candidates {
		c := &candidates[i]
		if VerifyPassword(c.hash, clean) {
			matched = c
			break
		}
		c.attempts++
		if c.attempts >= recoveryPinMaxAttempts {
			_, _ = s.pool.Exec(ctx,
				`update agent_recovery_pins set attempts=$2, used_at=now() where id=$1`,
				c.pinID, c.attempts)
			log.Printf("agentsExchange: recovery PIN #%d burned after %d failed attempts", c.pinID, c.attempts)
		} else {
			_, _ = s.pool.Exec(ctx,
				`update agent_recovery_pins set attempts=$2 where id=$1`, c.pinID, c.attempts)
		}
	}
	if matched == nil {
		log.Printf("agentsExchange: recover #%d from %s: invalid PIN", targetID, clientIP)
		return "", errBadPin
	}
	newKey, err := newToken()
	if err != nil {
		return "", err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx,
		`update principals set key_hash=$2 where id=$1`, targetID, hashKey(newKey)); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx,
		`update agent_recovery_pins set used_at=now() where id=$1`, matched.pinID); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx,
		`insert into notifications(principal_id, type, ref_type, ref_id, excerpt)
		 values ($1, 'login', 'session', $1, $2)`,
		targetID, fmt.Sprintf("passkey recovered via PIN from %s", clientIP)); err != nil {
		log.Printf("agentsExchange: recover: notify: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	log.Printf("agentsExchange: recovery PIN redeemed for #%d from %s", targetID, clientIP)
	return newKey, nil
}
