// Example service embedding tsbox: a small recipe API exposed to sandboxed
// TypeScript with role-based access, mounted under /v1/code next to the
// service's own routes. Run:  go run ./examples/recipes
//
//	curl -s localhost:8080/v1/code/api.d.ts -H 'X-User: alice'
//	curl -s localhost:8080/v1/code/execute -H 'X-User: vera' \
//	  -d '{"code":"const r = await api.getRecipe({ id: input.id }); return r.name;","input":{"id":"r1"}}'
//
//	# or register once, run many times with different input
//	curl -s localhost:8080/v1/code/scripts -H 'X-User: vera' -d '{"code":"return await api.getRecipe({ id: input.id })"}'
//	curl -s localhost:8080/v1/code/scripts/<scriptId>/run -H 'X-User: vera' -d '{"input":{"id":"r1"}}'
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"

	"github.com/bbaga/tsbox"
	"github.com/bbaga/tsbox/httpapi"
)

// ---- Domain types: these become the TypeScript interfaces the model sees ----

type Recipe struct {
	ID          string       `json:"id"`
	Name        string       `json:"name"`
	Servings    int          `json:"servings"`
	Ingredients []Ingredient `json:"ingredients"`
}

type Ingredient struct {
	Name     string  `json:"name"`
	Quantity float64 `json:"quantity"`
	Unit     string  `json:"unit" doc:"g, ml or pcs"`
}

type SearchInput struct {
	Query string `json:"query" doc:"Case-insensitive substring of the recipe name"`
	Limit int    `json:"limit,omitempty"`
}

type IDInput struct {
	ID string `json:"id"`
}

type PriceOutput struct {
	Ingredient string  `json:"ingredient"`
	PricePerKg float64 `json:"pricePerKg"`
	Currency   string  `json:"currency"`
}

type NameInput struct {
	Name string `json:"name"`
}

type UpdateServingsInput struct {
	ID       string `json:"id"`
	Servings int    `json:"servings"`
}

type CreateRecipeInput struct {
	Name        string       `json:"name"`
	Servings    int          `json:"servings"`
	Ingredients []Ingredient `json:"ingredients"`
}

type OK struct {
	OK bool `json:"ok"`
}

// ---- In-memory store ----

type store struct {
	mu      sync.Mutex
	recipes map[string]Recipe
	nextID  int
}

func newStore() *store {
	return &store{nextID: 3, recipes: map[string]Recipe{
		"r1": {ID: "r1", Name: "Tomato soup", Servings: 4, Ingredients: []Ingredient{{"tomato", 800, "g"}, {"onion", 1, "pcs"}}},
		"r2": {ID: "r2", Name: "Mushroom risotto", Servings: 2, Ingredients: []Ingredient{{"rice", 200, "g"}, {"mushroom", 250, "g"}}},
	}}
}

func buildRegistry(s *store) *tsbox.Registry {
	reg := tsbox.NewRegistry()

	tsbox.Register(reg, tsbox.Spec{Name: "searchRecipes", Requires: "recipes:read",
		Doc: "Find recipes whose name contains the query."},
		func(ctx context.Context, in SearchInput) ([]Recipe, error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			out := []Recipe{}
			for _, r := range s.recipes {
				if strings.Contains(strings.ToLower(r.Name), strings.ToLower(in.Query)) {
					out = append(out, r)
				}
				if in.Limit > 0 && len(out) >= in.Limit {
					break
				}
			}
			return out, nil
		})

	tsbox.Register(reg, tsbox.Spec{Name: "getRecipe", Requires: "recipes:read",
		Doc: "Get a recipe by id."},
		func(ctx context.Context, in IDInput) (Recipe, error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			r, ok := s.recipes[in.ID]
			if !ok {
				return Recipe{}, fmt.Errorf("recipe %q not found", in.ID)
			}
			return r, nil
		})

	// Holds a credential the sandboxed code never sees.
	const pricingAPIKey = "example-pricing-credential" // placeholder; load from your secret store
	tsbox.Register(reg, tsbox.Spec{Name: "getIngredientPrice", Requires: "prices:read",
		Doc: "Current market price for an ingredient."},
		func(ctx context.Context, in NameInput) (PriceOutput, error) {
			_ = pricingAPIKey // would be sent to the pricing service here
			return PriceOutput{Ingredient: in.Name, PricePerKg: float64(len(in.Name)) * 0.7, Currency: "EUR"}, nil
		})

	tsbox.Register(reg, tsbox.Spec{Name: "updateServings", Requires: "recipes:update",
		Doc: "Change the number of servings of a recipe."},
		func(ctx context.Context, in UpdateServingsInput) (Recipe, error) {
			if in.Servings < 1 || in.Servings > 100 {
				return Recipe{}, errors.New("servings must be 1..100")
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			r, ok := s.recipes[in.ID]
			if !ok {
				return Recipe{}, fmt.Errorf("recipe %q not found", in.ID)
			}
			r.Servings = in.Servings
			s.recipes[in.ID] = r
			return r, nil
		})

	tsbox.Register(reg, tsbox.Spec{Name: "createRecipe", Requires: "recipes:create",
		Doc: "Create a new recipe."},
		func(ctx context.Context, in CreateRecipeInput) (Recipe, error) {
			if in.Name == "" {
				return Recipe{}, errors.New("name is required")
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			r := Recipe{ID: fmt.Sprintf("r%d", s.nextID), Name: in.Name, Servings: in.Servings, Ingredients: in.Ingredients}
			s.nextID++
			s.recipes[r.ID] = r
			return r, nil
		})

	tsbox.Register(reg, tsbox.Spec{Name: "deleteRecipe", Requires: "recipes:delete",
		Doc: "Permanently delete a recipe."},
		func(ctx context.Context, in IDInput) (OK, error) {
			p, _ := tsbox.PrincipalFrom(ctx)
			log.Printf("audit: %s deleted recipe %s", p.ID, in.ID)
			s.mu.Lock()
			defer s.mu.Unlock()
			delete(s.recipes, in.ID)
			return OK{true}, nil
		})

	return reg
}

// Roles: read-only, partial write, full access.
var policy = tsbox.Policy{
	"viewer": {"recipes:read"},
	"editor": {"recipes:read", "recipes:update", "prices:read"},
	"admin":  {"*"},
}

// Stand-in for real authentication (session, JWT, ...). Never trust roles
// sent by the client.
var users = map[string]tsbox.Principal{
	"vera":  {ID: "vera", Roles: []string{"viewer"}},
	"eddie": {ID: "eddie", Roles: []string{"editor"}},
	"alice": {ID: "alice", Roles: []string{"admin"}},
}

func authenticate(r *http.Request) (tsbox.Principal, error) {
	p, ok := users[r.Header.Get("X-User")]
	if !ok {
		return tsbox.Principal{}, errors.New("unknown user")
	}
	return p, nil
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "listen address")
	flag.Parse()

	sb, err := tsbox.New(buildRegistry(newStore()), policy, tsbox.DefaultConfig())
	if err != nil {
		log.Fatal(err)
	}
	defer sb.Close()

	code, err := httpapi.New(sb, httpapi.Options{
		Authenticate: authenticate,
		OnResult: func(r *http.Request, p tsbox.Principal, res tsbox.Result) {
			log.Printf("exec user=%s script=%s calls=%d %.2fms err=%q",
				p.ID, res.ScriptID, res.HostCalls, res.DurationMs, firstLine(res.Error))
		},
	})
	if err != nil {
		log.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "ok") })
	code.Mount(mux, "/v1/code") // any prefix you like

	log.Println("listening on " + *addr)
	log.Fatal(http.ListenAndServe(*addr, mux))
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}
