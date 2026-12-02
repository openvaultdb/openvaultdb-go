package license

import (
	"fmt"
	json "github.com/openvaultdb/openvaultdb-go/internal/jsoncompat"
	"net/url"
	"sort"
)

type Scope string

const (
	ServerScope    Scope = "server"
	DatabaseScope  Scope = "database"
	RecordsetScope Scope = "recordset"
)

type Identity struct {
	ServerID   string `json:"serverId"`
	DatabaseID string `json:"databaseId,omitempty"`
	Recordset  string `json:"recordset,omitempty"`
}

// SourceID encodes every identity component unambiguously, including punctuation.
func (i Identity) SourceID() string {
	return "ovdb:" + url.PathEscape(i.ServerID) + "/" + url.PathEscape(i.DatabaseID) + "/" + url.PathEscape(i.Recordset)
}

type Pin struct {
	Role       string `json:"role"`
	Repository string `json:"repository"`
	Revision   string `json:"revision"`
	Path       string `json:"path"`
	SHA256     string `json:"sha256"`
	Bytes      int64  `json:"bytes"`
}
type Notice struct {
	Text string `json:"text"`
	URL  string `json:"url,omitempty"`
}

// PublisherHTMLDefinition records reviewed publisher metadata, not returned
// dataset rows. Page hashes identify the observed HTML; trusted preparation
// verifies the observations without retaining those pages. This does not grant
// rights, assert a CSV response shape, or authenticate the configured approver.
type PublisherHTMLDefinition struct {
	Format         string   `json:"format"`
	RegistryURL    string   `json:"registryUrl"`
	RegistrySHA256 string   `json:"registrySha256"`
	RegistryBytes  int64    `json:"registryBytes"`
	TermsURL       string   `json:"termsUrl"`
	TermsSHA256    string   `json:"termsSha256"`
	TermsBytes     int64    `json:"termsBytes"`
	ObservedAt     string   `json:"observedAt"`
	ResourceURL    string   `json:"resourceUrl"`
	NativeFields   []string `json:"nativeFields"`
	RightsScope    string   `json:"rightsScope"`
}

// SourceRight is a source-data terms inventory entry, not an output license.
// This reader foundation emits only unpinned author declarations. Publisher
// evidence must be verified by publication/preparation before attaching pins.
type SourceRight struct {
	SourceID                string                   `json:"sourceId"`
	Source                  Identity                 `json:"source"`
	Declaration             Declaration              `json:"declaration"`
	DeclarationScope        Scope                    `json:"declarationScope"`
	DeclaredAt              Identity                 `json:"declaredAt"`
	EvidenceOrigin          string                   `json:"evidenceOrigin"`
	Pins                    []Pin                    `json:"pins"`
	Attribution             *Notice                  `json:"attribution,omitempty"`
	FreeSource              *Notice                  `json:"freeSource,omitempty"`
	Transformations         []string                 `json:"transformations"`
	PublisherHTMLDefinition *PublisherHTMLDefinition `json:"publisherHtmlDefinition,omitempty"`
}

// Resolve validates every supplied override. It chooses one whole declaration;
// fields of parent and child declarations are never combined.
func Resolve(source Identity, server, database, recordset *Declaration) (*SourceRight, error) {
	if source.ServerID == "" {
		return nil, fmt.Errorf("source rights require a configured server identity")
	}
	for _, d := range []*Declaration{server, database, recordset} {
		if d != nil {
			if err := d.Validate(Directory); err != nil {
				return nil, err
			}
		}
	}
	d, scope, at := server, ServerScope, Identity{ServerID: source.ServerID}
	if source.DatabaseID != "" && database != nil {
		d, scope, at = database, DatabaseScope, Identity{ServerID: source.ServerID, DatabaseID: source.DatabaseID}
	}
	if source.Recordset != "" && recordset != nil {
		d, scope, at = recordset, RecordsetScope, source
	}
	if d == nil {
		return nil, nil
	}
	origin := "server-declared"
	if d.Legacy() {
		origin = "legacy-metadata"
	}
	return &SourceRight{SourceID: source.SourceID(), Source: source, Declaration: d.Normalized(), DeclarationScope: scope, DeclaredAt: at, EvidenceOrigin: origin, Pins: []Pin{}, Transformations: []string{}}, nil
}

var jsonMarshal = json.Marshal

// Inventory returns deterministic distinct source identities and rejects stale
// conflicting evidence. Its encoded size is reserved before releasing data.
func Inventory(rights []SourceRight) ([]SourceRight, int, error) {
	byID := map[string]SourceRight{}
	encodedBytes := 2
	for _, right := range rights {
		if prior, ok := byID[right.SourceID]; ok {
			a, _ := jsonMarshal(prior)
			b, _ := jsonMarshal(right)
			if string(a) != string(b) {
				return nil, 0, fmt.Errorf("conflicting source rights")
			}
			continue
		}
		encoded, err := jsonMarshal(right)
		if err != nil {
			return nil, 0, err
		}
		if len(byID) > 0 {
			encodedBytes++
		}
		encodedBytes += len(encoded)
		if encodedBytes > MaxEvidenceBytes {
			return nil, 0, fmt.Errorf("source rights exceed 256 KiB evidence limit")
		}
		byID[right.SourceID] = right
	}
	out := make([]SourceRight, 0, len(byID))
	for _, right := range byID {
		out = append(out, right)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SourceID < out[j].SourceID })
	encoded, err := jsonMarshal(out)
	if err != nil {
		return nil, 0, err
	}
	if len(encoded) > MaxEvidenceBytes {
		return nil, 0, fmt.Errorf("source rights exceed 256 KiB evidence limit")
	}
	return out, len(encoded), nil
}
