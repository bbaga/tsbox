package tsbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"github.com/bbaga/tsbox"
)

type Recipe struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Servings int    `json:"servings"`
}

type IDInput struct {
	ID string `json:"id" doc:"Recipe id, e.g. r1"`
}

// A complete setup: register a function, define roles, run a script.
// (Examples are compiled but not run by `go test`: they need the engine.)
func Example() {
	reg := tsbox.NewRegistry()
	tsbox.Register(reg, tsbox.Spec{Name: "getRecipe", Requires: "recipes:read", Doc: "Get a recipe by id."},
		func(ctx context.Context, in IDInput) (Recipe, error) {
			if in.ID != "r1" {
				return Recipe{}, fmt.Errorf("recipe %q not found", in.ID)
			}
			return Recipe{ID: "r1", Name: "Tomato soup", Servings: 4}, nil
		})

	policy := tsbox.Policy{"viewer": {"recipes:read"}, "admin": {"*"}}

	cfg := tsbox.DefaultConfig()
	cfg.EnginePath = "/opt/tsbox/engine.wasm" // or set TSBOX_ENGINE_PATH
	sb, err := tsbox.New(reg, policy, cfg)
	if err != nil {
		log.Fatal(err)
	}
	defer sb.Close()

	viewer := tsbox.Principal{ID: "u1", Roles: []string{"viewer"}}
	res := sb.Execute(context.Background(), viewer,
		`const r = await api.getRecipe({ id: input.id }); return r.name;`,
		json.RawMessage(`{"id":"r1"}`))
	fmt.Println(string(res.Result), res.Error)
}

// Register a script once and run it with different input.
func ExampleSandbox_Run() {
	var sb *tsbox.Sandbox // from tsbox.New
	ctx := context.Background()
	viewer := tsbox.Principal{ID: "u1", Roles: []string{"viewer"}}

	code := `return (await api.getRecipe({ id: input.id })).servings`
	id, err := sb.Prepare(code)
	if err != nil {
		log.Fatal(err) // compile error
	}
	for _, recipeID := range []string{"r1", "r2"} {
		input := json.RawMessage(fmt.Sprintf(`{"id":%q}`, recipeID))
		res := sb.Run(ctx, viewer, id, input)
		if errors.Is(res.Err(), tsbox.ErrUnknownScript) {
			// Evicted from the cache: prepare again (same id) and retry.
			id, _ = sb.Prepare(code)
			res = sb.Run(ctx, viewer, id, input)
		}
		fmt.Println(string(res.Result), res.Error)
	}
}

// Show a model (or a client) exactly the API this caller may use.
func ExampleSandbox_Declarations() {
	var sb *tsbox.Sandbox // from tsbox.New
	viewer := tsbox.Principal{ID: "u1", Roles: []string{"viewer"}}
	fmt.Println(sb.Declarations(viewer))
	// interface IDInput {
	//   /** Recipe id, e.g. r1 */
	//   id: string;
	// }
	// …
	// declare const api: {
	//   /** Get a recipe by id. */
	//   getRecipe(input: IDInput): Promise<Recipe>;
	// };
}

// Check per-record rules inside a handler using the caller from the context.
func ExamplePrincipalFrom() {
	handler := func(ctx context.Context, in IDInput) (Recipe, error) {
		p, _ := tsbox.PrincipalFrom(ctx)
		if !ownsRecipe(p.ID, in.ID) {
			return Recipe{}, errors.New("recipe not found") // don't reveal it exists
		}
		return loadRecipe(in.ID), nil
	}

	// Unit-test the handler directly with WithPrincipal.
	ctx := tsbox.WithPrincipal(context.Background(), tsbox.Principal{ID: "someone-else"})
	_, err := handler(ctx, IDInput{ID: "r1"})
	fmt.Println(err)
	// Output: recipe not found
}

func ownsRecipe(userID, recipeID string) bool { return userID == "u1" }
func loadRecipe(id string) Recipe             { return Recipe{ID: id} }
