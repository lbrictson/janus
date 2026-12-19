package pkg

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lbrictson/janus/ent"
	"github.com/lbrictson/janus/ent/oauthclient"
	"github.com/lbrictson/janus/ent/oauthcode"
	"github.com/lbrictson/janus/ent/oauthgrant"
)

// Janus is its own OAuth 2.1 authorization server, for one purpose: letting an MCP client
// act as a Janus user without that user handing it a password or an API key. It follows the
// MCP authorization specification:
//
//   - clients are public, they have no secret and must use PKCE (S256)
//   - a client names itself with the URL of its metadata document, or registers itself
//     first (dynamic client registration, kept for clients that predate metadata documents)
//   - a user approves each client on a consent page after signing in the usual way
//   - access tokens are short lived and opaque, refresh tokens are replaced on every use
//
// Only hashes of codes and tokens are stored. The HTTP side is in oauth_routes.go.

const (
	// oauthScope is the one scope there is. A token lets its client do what its user can do
	// through the MCP endpoint, project permissions decide the rest.
	oauthScope = "mcp"

	oauthCodeLifetime         = 2 * time.Minute
	oauthAccessTokenLifetime  = 1 * time.Hour
	oauthRefreshTokenLifetime = 30 * 24 * time.Hour
	// A registered client nobody has been asked to approve for this long is removed
	oauthUnusedClientLifetime = 90 * 24 * time.Hour

	oauthCodePrefix         = "janus_ac_"
	oauthAccessTokenPrefix  = "janus_at_"
	oauthRefreshTokenPrefix = "janus_rt_"

	maxRedirectURILength = 2000
	maxRedirectURIs      = 10
)

// oauthIssuer is the authorization server's identifier, the server's own base URL
func oauthIssuer(config Config) string {
	return strings.TrimRight(config.ServerURL, "/")
}

// mcpResourceURL is the MCP endpoint, the one resource tokens are issued for
func mcpResourceURL(config Config) string {
	return oauthIssuer(config) + "/mcp"
}

// sameResource compares two resource identifiers the way the MCP specification asks
// clients to write them: without a trailing slash
func sameResource(a string, b string) bool {
	return strings.TrimRight(a, "/") == strings.TrimRight(b, "/")
}

// newOAuthSecret returns an unguessable code or token. The prefix says what it is, which
// helps a person (or a secret scanner) who finds one.
func newOAuthSecret(prefix string) string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("source of randomness unavailable: " + err.Error())
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

// hashOAuthSecret is how codes and tokens are stored. They are long and random, so a plain
// hash is enough: there is nothing to guess.
func hashOAuthSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// oauthError is an error to hand back to an OAuth client, in the protocol's own terms
type oauthError struct {
	Code        string
	Description string
	Status      int
}

func (e *oauthError) Error() string {
	return e.Code + ": " + e.Description
}

func invalidGrant(description string) *oauthError {
	return &oauthError{Code: "invalid_grant", Description: description, Status: http.StatusBadRequest}
}

// oauthClient is a client as the authorization endpoint needs to know it
type oauthClient struct {
	ID           string
	Name         string
	RedirectURIs []string
	// MetadataDocument is true for a client named by the URL of its metadata document,
	// false for one that registered itself
	MetadataDocument bool
}

var errUnknownOAuthClient = errors.New("unknown client")

// resolveOAuthClient finds the client a client_id names. Resolving a metadata document
// makes an outbound request, so only call this for a signed in user.
func resolveOAuthClient(ctx context.Context, db *ent.Client, clientID string) (*oauthClient, error) {
	if clientID == "" {
		return nil, errUnknownOAuthClient
	}
	if isClientMetadataURL(clientID) {
		return fetchClientMetadata(ctx, clientID)
	}
	row, err := db.OauthClient.Query().Where(oauthclient.ClientIDEQ(clientID)).Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, errUnknownOAuthClient
		}
		return nil, err
	}
	return &oauthClient{ID: row.ClientID, Name: row.Name, RedirectURIs: row.RedirectUris}, nil
}

// isLoopbackHost reports whether a URL's host is this machine: localhost or a loopback address
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// validateRedirectURI checks a redirect URI a client wants to register. It has to be HTTPS,
// or plain HTTP to the user's own machine, which is how desktop and command line clients
// receive the answer.
func validateRedirectURI(raw string) error {
	if raw == "" {
		return errors.New("redirect URI is empty")
	}
	if len(raw) > maxRedirectURILength {
		return errors.New("redirect URI is too long")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("redirect URI %q is not an absolute URL", raw)
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return fmt.Errorf("redirect URI %q must not have a fragment", raw)
	}
	if u.User != nil {
		return fmt.Errorf("redirect URI %q must not carry credentials", raw)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if isLoopbackHost(u.Hostname()) {
			return nil
		}
		return fmt.Errorf("redirect URI %q must use https, plain http is only allowed for localhost", raw)
	default:
		return fmt.Errorf("redirect URI %q must use https, or http for localhost", raw)
	}
}

// redirectURIAllowed reports whether a client may be sent back to requested. It has to be
// one of the client's registered URIs exactly, with one exception: for a URI on the user's
// own machine the port may differ, because desktop clients listen on whichever port is free
// (RFC 8252 section 7.3).
func redirectURIAllowed(registered []string, requested string) bool {
	if requested == "" {
		return false
	}
	for _, r := range registered {
		if r == requested {
			return true
		}
	}
	want, err := url.Parse(requested)
	if err != nil || want.Scheme != "http" || !isLoopbackHost(want.Hostname()) || want.User != nil || want.Fragment != "" {
		return false
	}
	for _, r := range registered {
		have, err := url.Parse(r)
		if err != nil || have.Scheme != "http" || !isLoopbackHost(have.Hostname()) {
			continue
		}
		if strings.EqualFold(have.Hostname(), want.Hostname()) && have.Path == want.Path && have.RawQuery == want.RawQuery {
			return true
		}
	}
	return false
}

// isClientMetadataURL reports whether a client_id is the URL of a client metadata document:
// an https URL with a path
func isClientMetadataURL(clientID string) bool {
	if !strings.HasPrefix(clientID, "https://") || len(clientID) > maxRedirectURILength {
		return false
	}
	u, err := url.Parse(clientID)
	if err != nil {
		return false
	}
	return u.Host != "" && u.User == nil && u.Fragment == "" && !strings.Contains(clientID, "#") && u.Path != "" && u.Path != "/"
}

// oauthMaxClients caps registered clients, registration is open to anyone who can reach
// Janus. A variable so a test can lower it.
var oauthMaxClients = 5000

const (
	clientMetadataMaxBytes    = 64 * 1024
	clientMetadataCacheFor    = 15 * time.Minute
	clientMetadataFailCache   = 1 * time.Minute
	clientMetadataCacheMaxLen = 500
)

type clientMetadataCacheEntry struct {
	client  *oauthClient
	err     error
	expires time.Time
}

var clientMetadataCache = map[string]clientMetadataCacheEntry{}
var clientMetadataCacheLock sync.Mutex

// clientMetadataHTTPClient fetches client metadata documents. A document's URL comes from
// whoever starts an authorization request, so the client never follows a redirect and never
// connects to an address inside the network Janus runs in.
var clientMetadataHTTPClient = &http.Client{
	Timeout: 5 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
	Transport: &http.Transport{
		// No proxy: the address check below has to see the real destination
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout: 5 * time.Second,
			Control: refuseNonPublicAddress,
		}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 5 * time.Second,
		MaxIdleConns:          2,
		IdleConnTimeout:       30 * time.Second,
	},
}

// nonPublicNetworks are address ranges that isPublicAddress refuses beyond the ones netip
// already knows how to name
var nonPublicNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // carrier grade NAT
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"), // NAT64, reaches IPv4 addresses
	netip.MustParsePrefix("2002::/16"),    // 6to4, reaches IPv4 addresses
}

// isPublicAddress reports whether an address is out on the internet, rather than this
// machine, a private network or a cloud provider's metadata service
func isPublicAddress(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.IsLoopback() || addr.IsPrivate() || addr.IsUnspecified() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsInterfaceLocalMulticast() || addr.IsMulticast() {
		return false
	}
	for _, n := range nonPublicNetworks {
		if n.Contains(addr) {
			return false
		}
	}
	return true
}

// refuseNonPublicAddress runs just before a connection is made, with the address the name
// resolved to, so a name that points inside the network is caught as well
func refuseNonPublicAddress(_ string, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return err
	}
	if !isPublicAddress(addr) {
		return fmt.Errorf("refusing to connect to %s, it is not a public address", host)
	}
	return nil
}

// fetchClientMetadata resolves a client named by the URL of its metadata document, from
// the cache when it was fetched recently. Failures are cached briefly too, so a bad URL
// cannot be used to make Janus request it over and over.
func fetchClientMetadata(ctx context.Context, clientID string) (*oauthClient, error) {
	now := time.Now()
	clientMetadataCacheLock.Lock()
	entry, ok := clientMetadataCache[clientID]
	clientMetadataCacheLock.Unlock()
	if ok && now.Before(entry.expires) {
		return entry.client, entry.err
	}
	client, err := downloadClientMetadata(ctx, clientID)
	entry = clientMetadataCacheEntry{client: client, err: err, expires: now.Add(clientMetadataCacheFor)}
	if err != nil {
		slog.Warn("could not use client metadata document", "client_id", clientID, "error", err)
		entry.expires = now.Add(clientMetadataFailCache)
	}
	clientMetadataCacheLock.Lock()
	if len(clientMetadataCache) >= clientMetadataCacheMaxLen {
		clientMetadataCache = map[string]clientMetadataCacheEntry{}
	}
	clientMetadataCache[clientID] = entry
	clientMetadataCacheLock.Unlock()
	return client, err
}

func downloadClientMetadata(ctx context.Context, clientID string) (*oauthClient, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, clientID, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := clientMetadataHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not fetch the client metadata document: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("client metadata document answered with status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, clientMetadataMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("could not read the client metadata document: %w", err)
	}
	if len(body) > clientMetadataMaxBytes {
		return nil, errors.New("client metadata document is too large")
	}
	return parseClientMetadata(clientID, body)
}

// parseClientMetadata checks a client metadata document and turns it into a client. The
// document has to name the URL it was fetched from as its client_id, which is what ties a
// client to a web address its owner controls.
func parseClientMetadata(clientID string, body []byte) (*oauthClient, error) {
	var doc struct {
		ClientID                string   `json:"client_id"`
		ClientName              string   `json:"client_name"`
		RedirectURIs            []string `json:"redirect_uris"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, errors.New("client metadata document is not valid JSON")
	}
	if doc.ClientID != clientID {
		return nil, errors.New("client metadata document names a different client_id than its own URL")
	}
	if strings.HasPrefix(doc.TokenEndpointAuthMethod, "client_secret") {
		return nil, errors.New("client metadata document asks for a client secret, which a metadata document client cannot have")
	}
	if len(doc.RedirectURIs) == 0 {
		return nil, errors.New("client metadata document has no redirect_uris")
	}
	if len(doc.RedirectURIs) > maxRedirectURIs {
		return nil, errors.New("client metadata document has too many redirect_uris")
	}
	for _, r := range doc.RedirectURIs {
		if err := validateRedirectURI(r); err != nil {
			return nil, err
		}
	}
	name := cleanClientName(doc.ClientName)
	if name == "" {
		if u, err := url.Parse(clientID); err == nil {
			name = u.Host
		}
	}
	return &oauthClient{ID: clientID, Name: name, RedirectURIs: doc.RedirectURIs, MetadataDocument: true}, nil
}

// cleanClientName tidies the name a client gives itself. It is shown to people on the
// consent page, so it is kept to one short line.
func cleanClientName(name string) string {
	name = strings.Join(strings.Fields(name), " ")
	if len(name) > 100 {
		name = strings.ToValidUTF8(name[:100], "")
	}
	return name
}

// registerOAuthClient stores a client that registered itself
func registerOAuthClient(ctx context.Context, db *ent.Client, name string, redirectURIs []string) (*ent.OauthClient, error) {
	if len(redirectURIs) == 0 {
		return nil, &oauthError{Code: "invalid_redirect_uri", Description: "redirect_uris is required", Status: http.StatusBadRequest}
	}
	if len(redirectURIs) > maxRedirectURIs {
		return nil, &oauthError{Code: "invalid_redirect_uri", Description: "too many redirect_uris", Status: http.StatusBadRequest}
	}
	for _, r := range redirectURIs {
		if err := validateRedirectURI(r); err != nil {
			return nil, &oauthError{Code: "invalid_redirect_uri", Description: err.Error(), Status: http.StatusBadRequest}
		}
	}
	if err := makeRoomForOAuthClient(ctx, db); err != nil {
		return nil, err
	}
	name = cleanClientName(name)
	if name == "" {
		name = "MCP client"
	}
	return db.OauthClient.Create().
		SetClientID(newOAuthSecret("janus_client_")).
		SetName(name).
		SetRedirectUris(redirectURIs).
		Save(ctx)
}

// makeRoomForOAuthClient keeps registered clients under oauthMaxClients. When the limit is
// reached, the client nobody has used for the longest and that nobody has connected is
// removed to make room, so a flood of registrations cannot stop real clients from
// registering for long. Only when every client is connected is a registration turned away.
func makeRoomForOAuthClient(ctx context.Context, db *ent.Client) error {
	count, err := db.OauthClient.Query().Count(ctx)
	if err != nil {
		return err
	}
	if count < oauthMaxClients {
		return nil
	}
	candidates, err := db.OauthClient.Query().Order(ent.Asc(oauthclient.FieldLastUsedAt), ent.Asc(oauthclient.FieldID)).Limit(50).All(ctx)
	if err != nil {
		return err
	}
	for _, candidate := range candidates {
		connected, err := db.OauthGrant.Query().Where(oauthgrant.ClientIDEQ(candidate.ClientID)).Exist(ctx)
		if err != nil {
			return err
		}
		if !connected {
			return db.OauthClient.DeleteOneID(candidate.ID).Exec(ctx)
		}
	}
	return &oauthError{Code: "temporarily_unavailable", Description: "too many clients are registered, try again later", Status: http.StatusServiceUnavailable}
}

// verifyPKCE checks the code verifier of a token request against the S256 challenge the
// authorization request was made with
func verifyPKCE(verifier string, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	return subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(challenge)) == 1
}

// authorizeRequest is an authorization request that has passed validation
type authorizeRequest struct {
	Client        *oauthClient
	RedirectURI   string
	State         string
	CodeChallenge string
	Resource      string
}

// createAuthorizationCode records a user's approval of a client and returns the code the
// client exchanges for tokens
func createAuthorizationCode(ctx context.Context, db *ent.Client, u *ent.User, req authorizeRequest) (string, error) {
	code := newOAuthSecret(oauthCodePrefix)
	_, err := db.OauthCode.Create().
		SetCodeHash(hashOAuthSecret(code)).
		SetClientID(req.Client.ID).
		SetClientName(req.Client.Name).
		SetRedirectURI(req.RedirectURI).
		SetCodeChallenge(req.CodeChallenge).
		SetScope(oauthScope).
		SetResource(req.Resource).
		SetExpiresAt(time.Now().Add(oauthCodeLifetime)).
		SetUser(u).
		Save(ctx)
	if err != nil {
		return "", err
	}
	if !req.Client.MetadataDocument {
		// Keeps a registered client that is in use from being cleaned up
		if err := db.OauthClient.Update().Where(oauthclient.ClientIDEQ(req.Client.ID)).SetLastUsedAt(time.Now()).Exec(ctx); err != nil {
			slog.Error("failed to record use of oauth client", "error", err)
		}
	}
	return code, nil
}

// oauthTokens is what the token endpoint answers with
type oauthTokens struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

func newOAuthTokens() oauthTokens {
	return oauthTokens{
		AccessToken:  newOAuthSecret(oauthAccessTokenPrefix),
		TokenType:    "Bearer",
		ExpiresIn:    int(oauthAccessTokenLifetime.Seconds()),
		RefreshToken: newOAuthSecret(oauthRefreshTokenPrefix),
		Scope:        oauthScope,
	}
}

// exchangeAuthorizationCode turns an authorization code into tokens. A code works once:
// it is deleted before anything else is checked, so a second attempt finds nothing.
func exchangeAuthorizationCode(ctx context.Context, db *ent.Client, clientID string, code string, verifier string, redirectURI string, resource string) (*oauthTokens, error) {
	if code == "" || clientID == "" || verifier == "" {
		return nil, &oauthError{Code: "invalid_request", Description: "code, client_id and code_verifier are required", Status: http.StatusBadRequest}
	}
	row, err := db.OauthCode.Query().Where(oauthcode.CodeHashEQ(hashOAuthSecret(code))).WithUser().Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, invalidGrant("authorization code is not valid")
		}
		return nil, err
	}
	deleted, err := db.OauthCode.Delete().Where(oauthcode.IDEQ(row.ID)).Exec(ctx)
	if err != nil {
		return nil, err
	}
	if deleted != 1 {
		return nil, invalidGrant("authorization code is not valid")
	}
	if time.Now().After(row.ExpiresAt) {
		return nil, invalidGrant("authorization code has expired")
	}
	if row.ClientID != clientID {
		return nil, invalidGrant("authorization code was issued to another client")
	}
	if redirectURI != "" && redirectURI != row.RedirectURI {
		return nil, invalidGrant("redirect_uri does not match the authorization request")
	}
	if !verifyPKCE(verifier, row.CodeChallenge) {
		return nil, invalidGrant("code_verifier does not match the code_challenge")
	}
	if resource != "" && !sameResource(resource, row.Resource) {
		return nil, &oauthError{Code: "invalid_target", Description: "resource does not match the authorization request", Status: http.StatusBadRequest}
	}
	if row.Edges.User == nil {
		return nil, invalidGrant("authorization code is not valid")
	}
	tokens := newOAuthTokens()
	now := time.Now()
	_, err = db.OauthGrant.Create().
		SetClientID(row.ClientID).
		SetClientName(row.ClientName).
		SetScope(row.Scope).
		SetResource(row.Resource).
		SetAccessTokenHash(hashOAuthSecret(tokens.AccessToken)).
		SetAccessExpiresAt(now.Add(oauthAccessTokenLifetime)).
		SetRefreshTokenHash(hashOAuthSecret(tokens.RefreshToken)).
		SetRefreshExpiresAt(now.Add(oauthRefreshTokenLifetime)).
		SetUser(row.Edges.User).
		Save(ctx)
	if err != nil {
		return nil, err
	}
	return &tokens, nil
}

// refreshOAuthTokens swaps a refresh token for a new access token and a new refresh token.
// The old refresh token stops working. If it turns up again, somebody has a copy that
// should not exist, and the whole grant is revoked.
func refreshOAuthTokens(ctx context.Context, db *ent.Client, clientID string, refreshToken string, resource string) (*oauthTokens, error) {
	if refreshToken == "" || clientID == "" {
		return nil, &oauthError{Code: "invalid_request", Description: "refresh_token and client_id are required", Status: http.StatusBadRequest}
	}
	hash := hashOAuthSecret(refreshToken)
	grant, err := db.OauthGrant.Query().Where(oauthgrant.RefreshTokenHashEQ(hash)).Only(ctx)
	if err != nil {
		if !ent.IsNotFound(err) {
			return nil, err
		}
		revoked, err := db.OauthGrant.Delete().Where(oauthgrant.PreviousRefreshTokenHashEQ(hash)).Exec(ctx)
		if err != nil {
			return nil, err
		}
		if revoked > 0 {
			slog.Warn("a refresh token was used a second time, the app it belongs to was disconnected", "client_id", clientID)
		}
		return nil, invalidGrant("refresh token is not valid")
	}
	if grant.ClientID != clientID {
		return nil, invalidGrant("refresh token was issued to another client")
	}
	if time.Now().After(grant.RefreshExpiresAt) {
		return nil, invalidGrant("refresh token has expired")
	}
	if resource != "" && !sameResource(resource, grant.Resource) {
		return nil, &oauthError{Code: "invalid_target", Description: "resource does not match the one the token was issued for", Status: http.StatusBadRequest}
	}
	tokens := newOAuthTokens()
	now := time.Now()
	// Conditional on the hash it was found by, so two requests racing with the same
	// refresh token cannot both succeed
	updated, err := db.OauthGrant.Update().
		Where(oauthgrant.IDEQ(grant.ID), oauthgrant.RefreshTokenHashEQ(hash)).
		SetAccessTokenHash(hashOAuthSecret(tokens.AccessToken)).
		SetAccessExpiresAt(now.Add(oauthAccessTokenLifetime)).
		SetRefreshTokenHash(hashOAuthSecret(tokens.RefreshToken)).
		SetPreviousRefreshTokenHash(hash).
		SetRefreshExpiresAt(now.Add(oauthRefreshTokenLifetime)).
		SetLastUsedAt(now).
		Save(ctx)
	if err != nil {
		return nil, err
	}
	if updated != 1 {
		return nil, invalidGrant("refresh token is not valid")
	}
	return &tokens, nil
}

var errInvalidAccessToken = errors.New("access token is not valid")

// userForAccessToken finds the user an access token acts as, along with the grant it
// belongs to. The user is loaded fresh, so a change to their role or project access applies
// to tokens that were issued before it.
func userForAccessToken(ctx context.Context, db *ent.Client, token string) (*ent.User, *ent.OauthGrant, error) {
	if !strings.HasPrefix(token, oauthAccessTokenPrefix) {
		return nil, nil, errInvalidAccessToken
	}
	grant, err := db.OauthGrant.Query().Where(oauthgrant.AccessTokenHashEQ(hashOAuthSecret(token))).Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, nil, errInvalidAccessToken
		}
		return nil, nil, err
	}
	now := time.Now()
	if now.After(grant.AccessExpiresAt) {
		return nil, nil, errInvalidAccessToken
	}
	u, err := grant.QueryUser().WithProjectUsers().Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, nil, errInvalidAccessToken
		}
		return nil, nil, err
	}
	if now.Sub(grant.LastUsedAt) > time.Minute {
		if err := db.OauthGrant.UpdateOneID(grant.ID).SetLastUsedAt(now).Exec(ctx); err != nil {
			slog.Error("failed to record use of oauth grant", "error", err)
		}
	}
	return u, grant, nil
}

// cleanOAuthRecords removes what has expired: codes nobody exchanged, grants whose refresh
// token ran out, and registered clients that nobody uses
func cleanOAuthRecords(ctx context.Context, db *ent.Client) error {
	now := time.Now()
	if _, err := db.OauthCode.Delete().Where(oauthcode.ExpiresAtLT(now)).Exec(ctx); err != nil {
		return err
	}
	if _, err := db.OauthGrant.Delete().Where(oauthgrant.RefreshExpiresAtLT(now)).Exec(ctx); err != nil {
		return err
	}
	stale, err := db.OauthClient.Query().Where(oauthclient.LastUsedAtLT(now.Add(-oauthUnusedClientLifetime))).All(ctx)
	if err != nil {
		return err
	}
	for _, client := range stale {
		inUse, err := db.OauthGrant.Query().Where(oauthgrant.ClientIDEQ(client.ClientID)).Exist(ctx)
		if err != nil {
			return err
		}
		if inUse {
			continue
		}
		if err := db.OauthClient.DeleteOneID(client.ID).Exec(ctx); err != nil {
			return err
		}
	}
	return nil
}

// RunOAuthCleaner runs cleanOAuthRecords every hour, for as long as the server runs
func RunOAuthCleaner(db *ent.Client) {
	for {
		if err := cleanOAuthRecords(context.Background(), db); err != nil {
			slog.Error("failed to clean up expired oauth records", "error", err)
		}
		time.Sleep(1 * time.Hour)
	}
}
