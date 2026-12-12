package ext

import (
	"fmt"

	"github.com/mind-vm/thinking-core/sandbox"
)

// StoreDoc is one indexed document surfaced to the sandbox by the
// stores primitive.
type StoreDoc struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	ChunkCount int64  `json:"chunkCount"`
}

// StoresBackend is the read surface the stores primitive needs. An
// application adapts its own document catalog to it (scoped to the
// session); this keeps this package free of that dependency.
type StoresBackend interface {
	// List returns every indexed document in the current scope.
	List() ([]StoreDoc, error)
	// Read returns the full text of one document (its chunks joined in
	// source order). An unknown id yields an empty string, no error.
	Read(documentID string) (string, error)
}

// StoresPack exposes a `stores` object with `list()` and `read(id)` for
// inspecting the indexed document corpus from inside the sandbox.
func StoresPack(backend StoresBackend) sandbox.Pack {
	return sandbox.Pack{
		Name:        "stores",
		Description: "Inspect the indexed document corpus — stores.list() / stores.read(id)",
		Prompt: `// --- Stores ---
/** The indexed document corpus. */
declare const stores: {
  /** List indexed documents. */
  list(): { id: string; title: string; chunkCount: number }[];
  /** Full text of one document by id (chunks joined in source order). */
  read(documentId: string): string;
};`,
		HelpEntries: map[string]string{
			"stores": `stores.list() — List indexed documents: [{ id, title, chunkCount }].
stores.read(id) — Return the full text of one document.
  Example: var docs = stores.list(); var text = stores.read(docs[0].id);`,
		},
		Funcs: []sandbox.FuncSpec{
			{
				Name:         "stores.list",
				Class:        sandbox.Read,
				NoSimulation: "the indexed documents are the world's own data; the scenario answers stores.list",
				Handler: func(sandbox.Call) (any, error) {
					if backend == nil {
						return nil, fmt.Errorf("stores.list: no stores backend configured")
					}
					docs, err := backend.List()
					if err != nil {
						return nil, fmt.Errorf("stores.list: %w", err)
					}
					out := make([]map[string]any, 0, len(docs))
					for _, d := range docs {
						out = append(out, map[string]any{"id": d.ID, "title": d.Title, "chunkCount": d.ChunkCount})
					}
					return out, nil
				},
			},
			{
				Name:         "stores.read",
				Class:        sandbox.Read,
				NoSimulation: "a document's text is the world's own data; the scenario answers stores.read",
				Validate: func(c sandbox.Call) error {
					if c.String(0) == "" {
						return fmt.Errorf("stores.read: documentId is required")
					}
					return nil
				},
				Handler: func(c sandbox.Call) (any, error) {
					if backend == nil {
						return nil, fmt.Errorf("stores.read: no stores backend configured")
					}
					id := c.String(0)
					text, err := backend.Read(id)
					if err != nil {
						return nil, fmt.Errorf("stores.read(%q): %w", id, err)
					}
					return text, nil
				},
			},
		},
	}
}
