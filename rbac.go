package tsbox

import (
	"context"
	"fmt"
	"strings"
)

// Permission is "resource:action", e.g. "recipes:read". Grants may use
// wildcards: "recipes:*" or "*".
type Permission string

// Principal is who an execution runs as. Authenticate the caller in your
// server and build this from your user store; never take it from the request body.
type Principal struct {
	ID    string
	Roles []string
}

// Policy maps role names to granted permissions.
type Policy map[string][]Permission

// PermissionSet is the resolved grants for one principal.
type PermissionSet map[Permission]struct{}

// Resolve returns the union of grants for the principal's roles. Unknown roles
// grant nothing.
func (p Policy) Resolve(pr Principal) PermissionSet {
	set := PermissionSet{}
	for _, role := range pr.Roles {
		for _, perm := range p[role] {
			set[perm] = struct{}{}
		}
	}
	return set
}

func (s PermissionSet) Has(want Permission) bool {
	if _, ok := s["*"]; ok {
		return true
	}
	if _, ok := s[want]; ok {
		return true
	}
	if res, _, ok := strings.Cut(string(want), ":"); ok {
		if _, ok := s[Permission(res+":*")]; ok {
			return true
		}
	}
	return false
}

type principalKey struct{}

// WithPrincipal returns a context carrying p, as the sandbox passes to host
// functions. Useful for unit-testing handlers directly.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFrom returns the principal of the execution calling a host function.
func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

// Validate reports an error if the policy grants a permission no registered function
// requires and that isn't a wildcard: catches typos like "recipe:read".
func (p Policy) Validate(r *Registry) error {
	known := map[Permission]bool{}
	resources := map[string]bool{}
	for _, f := range r.funcs {
		known[f.Requires] = true
		res, _, _ := strings.Cut(string(f.Requires), ":")
		resources[res] = true
	}
	for role, perms := range p {
		for _, perm := range perms {
			if perm == "*" || known[perm] {
				continue
			}
			if res, act, ok := strings.Cut(string(perm), ":"); ok && act == "*" && resources[res] {
				continue
			}
			return fmt.Errorf("role %q grants %q, which no function requires", role, perm)
		}
	}
	return nil
}
