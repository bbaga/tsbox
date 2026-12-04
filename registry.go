package tsbox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"sort"
)

// HostFunc is one capability exposed to sandboxed code as api.<Name>(input).
// Everything crosses the boundary as JSON, so no Go pointers or handles ever
// reach the guest.
type HostFunc struct {
	Name     string
	Doc      string
	Requires Permission
	inType   reflect.Type
	outType  reflect.Type
	call     func(ctx context.Context, input []byte) ([]byte, error)
}

// Spec describes a host function. Requires is the permission a principal
// needs to see and call it (e.g. "recipes:read").
type Spec struct {
	Name     string
	Doc      string
	Requires Permission
}

// Registry is the full catalogue of host functions. What a given execution can
// reach is the subset its principal is permitted (see Policy).
type Registry struct {
	funcs map[string]*HostFunc
}

func NewRegistry() *Registry { return &Registry{funcs: map[string]*HostFunc{}} }

var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Register exposes fn to the sandbox. In and Out must be JSON-serializable;
// their shapes are turned into TypeScript declarations for the model.
// Unknown input fields are rejected. Handlers can read the calling principal
// with PrincipalFrom(ctx) for row-level checks.
func Register[In, Out any](r *Registry, spec Spec, fn func(ctx context.Context, in In) (Out, error)) {
	if !identRe.MatchString(spec.Name) {
		panic(fmt.Sprintf("sandbox: invalid function name %q", spec.Name))
	}
	if spec.Requires == "" {
		panic(fmt.Sprintf("sandbox: %s must declare a required permission", spec.Name))
	}
	if _, dup := r.funcs[spec.Name]; dup {
		panic(fmt.Sprintf("sandbox: duplicate function %q", spec.Name))
	}
	r.funcs[spec.Name] = &HostFunc{
		Name:     spec.Name,
		Doc:      spec.Doc,
		Requires: spec.Requires,
		inType:   reflect.TypeFor[In](),
		outType:  reflect.TypeFor[Out](),
		call: func(ctx context.Context, raw []byte) ([]byte, error) {
			var in In
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&in); err != nil {
				return nil, fmt.Errorf("invalid input for %s: %v", spec.Name, err)
			}
			out, err := fn(ctx, in)
			if err != nil {
				return nil, err
			}
			return json.Marshal(out)
		},
	}
}

// allowed returns the sorted names of functions the permission set grants.
func (r *Registry) allowed(perms PermissionSet) []string {
	out := make([]string, 0, len(r.funcs))
	for n, f := range r.funcs {
		if perms.Has(f.Requires) {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}
