package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"k8s.io/utils/clock"

	"github.com/giantswarm/beekeeper/internal/config"
)

// Kind is the kind of caller.
type Kind string

const (
	// KindPrincipal is an organization's own identity, as which its runs
	// offer and cancel tasks. It never starts a session.
	KindPrincipal Kind = "principal"
	// KindPerson is a person, such as a runner's host.
	KindPerson Kind = "person"
)

// Caller is who calls.
type Caller struct {
	Kind Kind
	// Organization and Namespace are a principal's organization. A person's
	// membership is a SubjectAccessReview, not a claim.
	Organization string
	Namespace    string
	// Username and Groups are a person's, mapped from the token's claims the
	// way the kube-apiserver maps them.
	Username string
	Groups   []string
	// Subject names the caller in logs: `client:<id>` for a principal, the
	// username for a person.
	Subject string
}

// IsPrincipalOf reports whether the caller is the principal of the
// organization that owns namespace.
func (c Caller) IsPrincipalOf(namespace string) bool {
	return c.Kind == KindPrincipal && c.Namespace != "" && c.Namespace == namespace
}

// IsPerson reports whether the caller is a person.
func (c Caller) IsPerson() bool { return c.Kind == KindPerson && c.Username != "" }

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
	b, err := base64.RawURLEncoding.DecodeString(sub)
	if err != nil {
		return false
	}
	fields := map[uint64]string{}
	for len(b) > 0 {
		tag, n := uvarint(b)
		if n == 0 || tag&7 != 2 {
			return false
		}
		b = b[n:]
		size, n := uvarint(b)
		rest := b[n:]
		if n == 0 || size > uint64(len(rest)) {
			return false
		}
		field := tag >> 3
		if _, dup := fields[field]; dup || (field != 1 && field != 2) {
			return false
		}
		fields[field] = string(rest[:size])
		b = rest[size:]
	}
	return fields[1] == clientID && fields[2] == ""
}

func appendField(b []byte, field uint64, s string) []byte {
	b = appendUvarint(b, field<<3|2)
	b = appendUvarint(b, uint64(len(s)))
	return append(b, s...)
}

func appendUvarint(b []byte, v uint64) []byte {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

// uvarint decodes a protobuf varint and returns it with its length, or a
// length of 0 when b holds none.
func uvarint(b []byte) (uint64, int) {
	var v uint64
	for i := 0; i < len(b) && i < 10; i++ {
		v |= uint64(b[i]&0x7f) << (7 * i)
		if b[i] < 0x80 {
			return v, i + 1
		}
	}
	return 0, 0
}

// Authenticator verifies and classifies bearer tokens.
type Authenticator struct {
	verifier   Verifier
	classifier Classifier
	clock      clock.PassiveClock
}

// NewAuthenticator verifies tokens with v, classifies them with the
// configuration and checks expiry against clk.
func NewAuthenticator(v Verifier, c *config.Config, clk clock.PassiveClock) *Authenticator {
	return &Authenticator{verifier: v, classifier: NewClassifier(c), clock: clk}
}

// Caller verifies an unexpired caller's token and says who it is.
func (a *Authenticator) Caller(ctx context.Context, raw string) (Caller, error) {
	t, err := a.verifier.Verify(ctx, raw)
	if err != nil {
		return Caller{}, err
	}
	if !a.clock.Now().Before(t.Expiry) {
		return Caller{}, fmt.Errorf("%w: expired at %s", ErrExpiredToken, t.Expiry.UTC().Format(time.RFC3339))
	}
	return a.classifier.Classify(t)
}

// HostToken is the identity a runner's host token proves, and until when.
type HostToken struct {
	Caller
	Expiry time.Time
}

// Host verifies a runner's host token, which must be a person's. An expired
// token still says who the host is: the coordinator keeps it, and refuses
// offers while it is expired.
func (a *Authenticator) Host(ctx context.Context, raw string) (HostToken, error) {
	t, err := a.verifier.Verify(ctx, raw)
	if err != nil {
		return HostToken{}, err
	}
	c, err := a.classifier.Classify(t)
	if err != nil {
		return HostToken{}, err
	}
	if !c.IsPerson() {
		return HostToken{}, fmt.Errorf("%w: a host token must be a person's, not %s's", ErrInvalidToken, strings.TrimPrefix(c.Subject, "client:"))
	}
	return HostToken{Caller: c, Expiry: t.Expiry}, nil
}
