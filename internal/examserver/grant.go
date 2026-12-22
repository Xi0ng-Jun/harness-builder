package examserver

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"

	"harness-builder/internal/examproto"
)

var grantIDPattern = regexp.MustCompile(`^g[0-9a-f]{16}$`)

// Grant authorizes a client to run exams against a single registered pack.
// The raw token is returned once at creation; only its SHA-256 hash is stored.
type Grant struct {
	ID               string   `json:"id"`
	Pack             string   `json:"pack"`
	TokenHash        string   `json:"token_hash"`
	Uses             int      `json:"uses"`
	UsedSittings     []string `json:"used_sittings"`
	AllowedUIDs      []int    `json:"allowed_uids"`
	RequireApproval  bool     `json:"require_approval"`
	ApprovedRequests []string `json:"approved_requests"`
}

// GrantOptions configures a newly issued grant.
type GrantOptions struct {
	Pack            string
	Uses            int
	AllowedUIDs     []int
	RequireApproval bool
}

// CreateGrant creates a grant for an existing pack and returns it with its
// one-time raw token.
func (s *Store) CreateGrant(opts GrantOptions) (Grant, string, error) {
	if len(opts.Pack) != 64 {
		return Grant{}, "", errors.New("invalid pack hash")
	}
	if _, err := os.Lstat(s.packDir(opts.Pack)); err != nil {
		return Grant{}, "", errors.New("pack not found in store")
	}
	if opts.Uses < 1 {
		opts.Uses = 1
	}
	var rawID [8]byte
	if _, err := rand.Read(rawID[:]); err != nil {
		return Grant{}, "", err
	}
	token, err := examproto.NewToken()
	if err != nil {
		return Grant{}, "", err
	}
	g := Grant{
		ID:               "g" + hex.EncodeToString(rawID[:]),
		Pack:             opts.Pack,
		TokenHash:        examproto.HashToken(token),
		Uses:             opts.Uses,
		UsedSittings:     []string{},
		AllowedUIDs:      slices.Clone(opts.AllowedUIDs),
		RequireApproval:  opts.RequireApproval,
		ApprovedRequests: []string{},
	}
	if err := s.SaveGrant(g); err != nil {
		return Grant{}, "", err
	}
	if _, err := s.SignRecord("grant_created", map[string]any{
		"grant":            g.ID,
		"pack":             g.Pack,
		"uses":             g.Uses,
		"require_approval": g.RequireApproval,
	}); err != nil {
		return Grant{}, "", err
	}
	return g, token, nil
}

// LoadGrant reads a grant by ID.
func (s *Store) LoadGrant(id string) (Grant, error) {
	if !grantIDPattern.MatchString(id) {
		return Grant{}, errors.New("invalid grant id")
	}
	var g Grant
	if err := readJSONFile(s.grantPath(id), &g); err != nil {
		return Grant{}, fmt.Errorf("grant %s: %w", id, err)
	}
	return g, nil
}

// SaveGrant persists a grant atomically.
func (s *Store) SaveGrant(g Grant) error {
	if !grantIDPattern.MatchString(g.ID) {
		return errors.New("invalid grant id")
	}
	return writeJSONAtomic(s.grantPath(g.ID), g)
}

// ApproveRequest authorizes a pending start request ID under a
// require_approval grant.
func (s *Store) ApproveRequest(grantID, requestID string) error {
	return s.withLock("state", func() error {
		g, err := s.LoadGrant(grantID)
		if err != nil {
			return err
		}
		if !slices.Contains(g.ApprovedRequests, requestID) {
			g.ApprovedRequests = append(g.ApprovedRequests, requestID)
			if err := s.SaveGrant(g); err != nil {
				return err
			}
			if _, err := s.SignRecord("request_approved", map[string]any{
				"grant":   grantID,
				"request": requestID,
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// AllowsUID checks the optional Unix-socket uid allowlist.
func (g Grant) AllowsUID(uid int) bool {
	if len(g.AllowedUIDs) == 0 {
		return true
	}
	return slices.Contains(g.AllowedUIDs, uid)
}
