package main

import (
	"context"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/pgsty/barn/internal/image"
)

func TestRejectsStaleOrUnverifiedCatalog(t *testing.T) {
	data, err := image.EmbeddedCatalogBytes()
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	valid := image.ManifestState{Active: "remote.json", ActiveVersion: image.EmbeddedManifestVersion,
		ActiveDigest: hex.EncodeToString(digest[:]), KeyID: "trusted"}
	if err := checkIdentity(data, valid); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"new-revision", "changed-bytes", "unsigned", "embedded"} {
		t.Run(scenario, func(t *testing.T) {
			state := valid
			switch scenario {
			case "new-revision":
				state.ActiveVersion++
			case "changed-bytes":
				state.ActiveDigest = "different"
			case "unsigned":
				state.KeyID = ""
			case "embedded":
				state.Active = "embedded"
			}
			if checkIdentity(data, state) == nil {
				t.Fatal("unsafe release catalog accepted")
			}
		})
	}
}

func TestReleaseGateRequiresOnlyOfficialMLDSASidecar(t *testing.T) {
	data, err := image.EmbeddedCatalogBytes()
	if err != nil {
		t.Fatal(err)
	}
	key, err := mldsa.GenerateKey(mldsa.MLDSA87())
	if err != nil {
		t.Fatal(err)
	}
	sig, err := key.Sign(nil, data, &mldsa.Options{Context: "barn/catalog/v1"})
	if err != nil {
		t.Fatal(err)
	}
	sizes := make(map[string]int64)
	for _, e := range image.EmbeddedCatalog().Entries() {
		if slices.Contains(e.Channels, "stable") {
			sizes["/"+e.File] = e.ArtifactSize
		}
	}
	for _, scenario := range []string{"current", "missing", "tampered"} {
		t.Run(scenario, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/catalog.json":
					_, _ = w.Write(data)
				case "/catalog.json.sig":
					switch scenario {
					case "current":
						_, _ = w.Write(sig)
					case "tampered":
						_, _ = w.Write(sig[1:])
					default:
						http.NotFound(w, r)
					}
				default:
					size, ok := sizes[r.URL.Path]
					if scenario != "current" || !ok || r.Method != http.MethodHead {
						t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
						http.NotFound(w, r)
						return
					}
					w.Header().Set("Content-Length", fmt.Sprint(size))
				}
			}))
			defer server.Close()
			m := image.ManifestManager{DataRoot: t.TempDir(), Repository: server.URL,
				HTTPClient: server.Client(), Keys: []*mldsa.PublicKey{key.PublicKey()}}
			result, err := checkCatalog(t.Context(), m, false)
			if scenario != "current" {
				if err == nil {
					t.Fatalf("accepted %s signature", scenario)
				}
				return
			}
			if err != nil || result.KeyID == "" || result.StableArtifacts != len(sizes) || result.Revision != image.EmbeddedManifestVersion {
				t.Fatalf("signed catalog: %+v, %v", result, err)
			}
		})
	}
}

func TestArtifactGate(t *testing.T) {
	digest := sha256.Sum256([]byte("image"))
	entry := image.Entry{ArtifactSize: 5, SHA256: hex.EncodeToString(digest[:])}
	for _, tc := range []struct {
		name            string
		status          int
		body            string
		verify, wantErr bool
	}{
		{"available", 200, "image", false, false},
		{"removed", 404, "image", false, true},
		{"wrong-size", 200, "bad", false, true},
		{"bytes-verified", 200, "image", true, false},
		{"same-size-tampering", 200, "wrong", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", fmt.Sprint(len(tc.body)))
				w.WriteHeader(tc.status)
				if r.Method == http.MethodGet {
					_, _ = fmt.Fprint(w, tc.body)
				}
			}))
			defer server.Close()
			err := checkArtifact(context.Background(), server.Client(), server.URL, entry, tc.verify)
			if (err != nil) != tc.wantErr {
				t.Fatalf("error=%v, wantErr=%v", err, tc.wantErr)
			}
		})
	}
}
