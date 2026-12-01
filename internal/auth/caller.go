package auth

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"time"

	"k8s.io/utils/clock"

	"github.com/giantswarm/beekeeper/internal/config"
)

// Kind is the kind of caller.
type Kind string

const (
	// KindPrincipal is an organization's own identity, as which its workflows
	// offer and cancel tasks. It never starts a session.
	KindPrincipal Kind = "principal"
	// KindPerson is a person, such as a runner's host.
	KindPerson Kind = "person"
	// KindServiceAccount is a Kubernetes ServiceAccount, such as a cluster
	// runner's.
	KindServiceAccount Kind = "serviceaccount"
)

// Caller is who calls.
type Caller struct {
	Kind Kind
	// Organization and Namespace are a principal's organization. A person's
	// membership is a SubjectAccessReview, not a claim. Namespace is also a
	// ServiceAccount's namespace.
	Organization string
	Namespace    string
	// ServiceAccount is a ServiceAccount's name.
	ServiceAccount string
	// Username and Groups are a person's, mapped from the token's claims the
	// way the kube-apiserver maps them.
	Username string
	Groups   []string
	// Subject names the caller in logs: `client:<id>` for a principal, the
	// username for a person and for a ServiceAccount.
	Subject string
}

// IsPrincipalOf reports whether the caller is the principal of the
// organization that owns namespace.
func (c Caller) IsPrincipalOf(namespace string) bool {
	return c.Kind == KindPrincipal && c.Namespace != "" && c.Namespace == namespace
}

// IsPerson reports whether the caller is a person.
func (c Caller) IsPerson() bool { return c.Kind == KindPerson && c.Username != "" }

// IsServiceAccount reports whether the caller is a ServiceAccount.
func (c Caller) IsServiceAccount() bool {
	return c.Kind == KindServiceAccount && c.Namespace != "" && c.ServiceAccount != ""
}

// Classifier says who a verified token is.
type Classifier struct {
	principals map[string]config.Organization // by client ID
	claims     config.OIDC
}

// NewClassifier classifies tokens with the configuration's organizations
// and claim mapping.
func NewClassifier(c *config.Config) Classifier {
	cl := Classifier{principals: map[string]config.Organization{}, claims: c.OIDC}
	for _, o := range c.Organizations {
		cl.principals[o.Principal.ClientID] = o
	}
	return cl
}

// Classify says whether a verified token is an organization's principal or
// a person. It is the one place that knows the principal's token shape:
//
//   - azp is a principal's client ID, which maps to exactly one
//     organization. Nothing else selects the organization;
//   - sub is that client's own subject in Dex's encoding (DexClientSubject),
//     not a person who signed in through the client;
//   - there is no act claim.
//
// Every other token is a person's, whose username and groups come from the
// configured claims. A token that delegates (act) is refused, and so is one
// without a username.
func (c Classifier) Classify(t *Token) (Caller, error) {
	if _, ok := t.Claims["act"]; ok {
		return Caller{}, fmt.Errorf("%w: a token that acts for someone else (act) is not accepted", ErrInvalidToken)
	}
	azp, err := t.stringClaim("azp")
	if err != nil {
		return Caller{}, err
	}
	if o, ok := c.principals[azp]; ok && IsClientSubject(t.Subject, azp) {
		return Caller{Kind: KindPrincipal, Organization: o.Name, Namespace: o.Namespace, Subject: "client:" + azp}, nil
	}
	return c.person(t)
}

func (c Classifier) person(t *Token) (Caller, error) {
	name, err := t.stringClaim(c.claims.UsernameClaim)
	if err != nil {
		return Caller{}, err
	}
	if name == "" {
		return Caller{}, fmt.Errorf("%w: no %s claim", ErrInvalidToken, c.claims.UsernameClaim)
	}
	if c.claims.UsernameClaim == "email" {
		if raw, ok := t.Claims["email_verified"]; ok {
			var verified bool
			if err := json.Unmarshal(raw, &verified); err != nil || !verified {
				return Caller{}, fmt.Errorf("%w: email %s is not verified", ErrInvalidToken, name)
			}
		}
	}
	groups, err := t.stringsClaim(c.claims.GroupsClaim)
	if err != nil {
		return Caller{}, err
	}
	for i := range groups {
		groups[i] = c.claims.GroupsPrefix + groups[i]
	}
	username := c.claims.UsernamePrefix + name
	return Caller{Kind: KindPerson, Username: username, Groups: groups, Subject: username}, nil
}

// DexClientSubject is the sub of a client's own token at Dex: unpadded
// base64url of the protobuf IDTokenSubject{user_id: clientID} without a
// connector.
func DexClientSubject(clientID string) string { return DexSubject(clientID, "") }

// DexSubject is Dex's sub for a user of a connector: unpadded base64url of
// the protobuf IDTokenSubject{user_id, conn_id}, an empty connector omitted.
func DexSubject(userID, connID string) string {
	b := appendField(nil, 1, userID)
	if connID != "" {
		b = appendField(b, 2, connID)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// IsClientSubject reports whether sub is the client's own subject: Dex's
// IDTokenSubject with user_id clientID and an empty connector.
func IsClientSubject(sub, clientID string) bool {
	return sub == DexClientSubject(clientID)
}

func appendField(b []byte, field uint64, s string) []byte {
	b = binary.AppendUvarint(b, field<<3|2)
	b = binary.AppendUvarint(b, uint64(len(s)))
	return append(b, s...)
}

// Authenticator verifies and classifies bearer tokens.
type Authenticator struct {
	verifier   Verifier
	accounts   *TokenReviewer
	issuer     string
	classifier Classifier
	clock      clock.PassiveClock
}

// NewAuthenticator verifies the configured issuer's tokens with v, reviews
// a runner's other tokens with accounts, classifies them with the
// configuration and checks expiry against clk. A nil accounts refuses every
// ServiceAccount.
func NewAuthenticator(v Verifier, accounts *TokenReviewer, c *config.Config, clk clock.PassiveClock) *Authenticator {
	return &Authenticator{verifier: v, accounts: accounts, issuer: c.OIDC.IssuerURL, classifier: NewClassifier(c), clock: clk}
}

// Caller verifies an unexpired caller's token and says who it is.
func (a *Authenticator) Caller(ctx context.Context, raw string) (Caller, error) {
	c, _, err := a.caller(ctx, raw)
	return c, err
}

func (a *Authenticator) caller(ctx context.Context, raw string) (Caller, time.Time, error) {
	t, err := a.verifier.Verify(ctx, raw)
	if err != nil {
		return Caller{}, time.Time{}, err
	}
	if !a.clock.Now().Before(t.Expiry) {
		return Caller{}, time.Time{}, fmt.Errorf("%w: expired at %s", ErrExpiredToken, t.Expiry.UTC().Format(time.RFC3339))
	}
	c, err := a.classifier.Classify(t)
	return c, t.Expiry, err
}

// Credential is who a runner's bearer proves the runner acts as, and until
// when. A person's is also the host token Beekeeper keeps for the runner. A
// ServiceAccount's has no Expiry: its token is reviewed again once the
// cached review lapses.
type Credential struct {
	Caller
	Expiry time.Time
}

// Runner says who a runner's bearer is. Its unverified iss routes it: a
// token of the configured issuer must verify, be unexpired and be a
// person's; any other token is a ServiceAccount's, which a TokenReview
// checks. An organization's principal is never a runner.
func (a *Authenticator) Runner(ctx context.Context, raw string) (Credential, error) {
	claims, err := peek(raw)
	if err != nil {
		return Credential{}, err
	}
	if claims.Issuer != a.issuer {
		if a.accounts == nil {
			return Credential{}, fmt.Errorf("%w: issuer %q is not %s", ErrInvalidToken, claims.Issuer, a.issuer)
		}
		c, err := a.accounts.Review(ctx, raw)
		return Credential{Caller: c}, err
	}
	c, exp, err := a.caller(ctx, raw)
	if err != nil {
		return Credential{}, err
	}
	if !c.IsPerson() {
		return Credential{}, fmt.Errorf("%w: a runner acts as a person or a ServiceAccount, not as %s", ErrInvalidToken, c.Subject)
	}
	return Credential{Caller: c, Expiry: exp}, nil
}
