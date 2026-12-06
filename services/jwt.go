// Package services — jwt.go: JWT issuance/validation and request principal.
package services

import (
	"context"
	"errors"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

// Role is a SA Portal RBAC role.
type Role string

const (
	RoleSuperAdmin Role = "super_admin"
	RoleHRAdmin    Role = "hr_admin"
	RoleManager    Role = "manager"
	RoleLead       Role = "lead"
	RoleMarketing  Role = "marketing_user"
	RoleMD         Role = "md"
	RoleEmployee   Role = "employee"
)

// IsFieldStaff reports whether the role owns only their own data
// (legacy marketing_user and the new employee hierarchy level).
func (r Role) IsFieldStaff() bool {
	return r == RoleMarketing || r == RoleEmployee
}

// Valid reports whether r is a known role.
func (r Role) Valid() bool {
	switch r {
	case RoleSuperAdmin, RoleHRAdmin, RoleManager, RoleLead, RoleMarketing, RoleMD, RoleEmployee:
		return true
	}
	return false
}

// Principal is the authenticated caller attached to every request context.
type Principal struct {
	UserID uuid.UUID
	OrgID  uuid.UUID
	Role   Role
	Email  string
}

type ctxKey struct{}

// WithPrincipal stores the principal in the context.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, ctxKey{}, p)
}

// FromContext extracts the principal; ok is false for anonymous calls.
func FromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(ctxKey{}).(Principal)
	return p, ok
}

// Claims are the JWT claims embedded in access/refresh tokens.
type Claims struct {
	OrgID     uuid.UUID `json:"tid"`
	Role      Role      `json:"role"`
	Email     string    `json:"email"`
	TokenType string    `json:"typ"` // access | refresh
	jwt.RegisteredClaims
}

// Manager signs and validates tokens for one deployment.
type Manager struct {
	secret     []byte
	accessTTL  time.Duration
	refreshTTL time.Duration
}

func NewManager(secret string, accessTTL, refreshTTL time.Duration) *Manager {
	return &Manager{[]byte(secret), accessTTL, refreshTTL}
}

// IssueAccess creates a signed access token for the user.
func (m *Manager) IssueAccess(userID, orgID uuid.UUID, role Role, email string) (string, error) {
	return m.sign(userID, orgID, role, email, "access", m.accessTTL)
}

// IssueRefresh creates a signed refresh token for the user.
func (m *Manager) IssueRefresh(userID, orgID uuid.UUID, role Role, email string) (string, error) {
	return m.sign(userID, orgID, role, email, "refresh", m.refreshTTL)
}

func (m *Manager) sign(userID, orgID uuid.UUID, role Role, email, typ string, ttl time.Duration) (string, error) {
	now := time.Now()
	claims := Claims{
		OrgID:     orgID,
		Role:      role,
		Email:     email,
		TokenType: typ,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   userID.String(),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
			ID:        uuid.NewString(),
			Issuer:    "saportal",
		},
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(m.secret)
}

// Parse validates the token and returns its claims.
func (m *Manager) Parse(tokenStr string) (*Claims, error) {
	var claims Claims
	tok, err := jwt.ParseWithClaims(tokenStr, &claims, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, errors.New("unexpected signing method")
		}
		return m.secret, nil
	})
	if err != nil {
		return nil, err
	}
	if !tok.Valid {
		return nil, errors.New("invalid token")
	}
	return &claims, nil
}

// PrincipalFrom builds a Principal from validated claims.
func PrincipalFrom(c *Claims) (Principal, error) {
	uid, err := uuid.Parse(c.Subject)
	if err != nil {
		return Principal{}, err
	}
	return Principal{UserID: uid, OrgID: c.OrgID, Role: c.Role, Email: c.Email}, nil
}
