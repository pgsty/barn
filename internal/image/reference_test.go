package image

import "testing"

func TestParseImageReferenceGrammar(t *testing.T) {
	t.Parallel()
	tests := []struct {
		value string
		want  Reference
	}{
		{"", Reference{}},
		{"d13", Reference{Image: "d13"}},
		{" D13:Testing ", Reference{Image: "d13", Channel: "testing"}},
		{"d13@20260914.2601.2", Reference{Image: "d13", Version: "20260914.2601.2"}},
	}
	for _, test := range tests {
		got, err := ParseReference(test.value)
		if err != nil || got != test.want {
			t.Errorf("ParseReference(%q) = %#v, %v; want %#v", test.value, got, err, test.want)
		}
	}
	for _, value := range []string{"d13:stable@1", "d13:stable:next", "d13/path", "d13@", ":stable"} {
		if _, err := ParseReference(value); err == nil {
			t.Errorf("invalid reference %q accepted", value)
		}
	}
}

func TestCatalogResolvesDefaultChannelExactVersionAndAlias(t *testing.T) {
	t.Parallel()
	catalog := EmbeddedCatalog()
	defaultEntry, err := catalog.Entry("", "arm64")
	if err != nil || defaultEntry.Alias != "d13" || defaultEntry.Channel != "stable" || defaultEntry.Release != "20261217.2695.1" {
		t.Fatalf("default entry = %#v, %v", defaultEntry, err)
	}
	exact, err := catalog.Entry("debian13@20261217.2695.1", "arm64")
	if err != nil || exact.Alias != "d13" || exact.Channel != "" || exact.SHA256 != defaultEntry.SHA256 {
		t.Fatalf("exact entry = %#v, %v", exact, err)
	}
	if resolved, err := ResolveReference("Ubuntu:stable"); err != nil || resolved.Reference != "u26:stable" || resolved.Arch != "" {
		t.Fatalf("ResolveReference(Ubuntu:stable) = %#v, %v", resolved, err)
	}
	if resolved, err := ResolveReference("el10a:stable"); err != nil || resolved.Reference != "el10:stable" || resolved.Arch != "arm64" {
		t.Fatalf("ResolveReference(el10a:stable) = %#v, %v", resolved, err)
	}
	if resolved, err := ResolveVersionReference("d12i", "20261026"); err != nil || resolved.Reference != "d12@20261026" || resolved.Arch != "amd64" {
		t.Fatalf("ResolveVersionReference(d12i, 20261026) = %#v, %v", resolved, err)
	}
	for _, test := range []struct {
		reference string
		arch      string
		release   string
	}{
		{"el10@10.2.20260525.0", "amd64", "10.2.20260525.0"},
		{"rocky@10.2.20260525.0", "arm64", "10.2.20260525.0"},
		{"rocky9@9.8.20260525.2", "arm64", "9.8.20260525.2"},
		{"d12@20261026.2643.1", "amd64", "20261026.2643.1"},
		{"ubuntu22@20261020.0.1", "arm64", "20261020.0.1"},
		{"ubuntu26@20261016.0.1", "amd64", "20261016.0.1"},
	} {
		entry, err := catalog.Entry(test.reference, test.arch)
		if err != nil || entry.Release != test.release || entry.Channel != "" {
			t.Errorf("exact entry %s/%s = %#v, %v", test.reference, test.arch, entry, err)
		}
	}
	for _, test := range []struct {
		reference string
		arch      string
		release   string
	}{
		{"el9@9", "arm64", "9.9.20261112.1"},
		{"el10@10", "amd64", "10.3.20261112.1"},
		{"u24@20261017", "arm64", "20261017.0.1"},
	} {
		entry, err := catalog.Entry(test.reference, test.arch)
		if err != nil || entry.Release != test.release || entry.Channel != "" {
			t.Errorf("prefix entry %s/%s = %#v, %v", test.reference, test.arch, entry, err)
		}
	}
}

func TestNumericVersionPrefixSelectsSemanticLatestOnComponentBoundary(t *testing.T) {
	versions := map[string]CatalogVersion{
		"9.7.20251123.1": {},
		"9.7.20251123.2": {},
		"9.8.20260525.0": {},
		"9.10.2.0":       {},
	}
	for selector, want := range map[string]string{
		"9.7.20251123.1": "9.7.20251123.1",
		"9.7":            "9.7.20251123.2",
		"9":              "9.10.2.0",
	} {
		got, err := resolveVersion(versions, selector)
		if err != nil || got != want {
			t.Errorf("resolveVersion(%q) = %q, %v; want %q", selector, got, err, want)
		}
	}
	if got, err := resolveVersion(map[string]CatalogVersion{"9.7.1": {}, "9.70.1": {}}, "9.7"); err != nil || got != "9.7.1" {
		t.Fatalf("component-boundary resolution = %q, %v", got, err)
	}
	for _, selector := range []string{"8", "9.x"} {
		if _, err := resolveVersion(versions, selector); err == nil {
			t.Errorf("invalid/unmatched selector %q was accepted", selector)
		}
	}
}

func TestCurrentCatalogPinnedImageIdentity(t *testing.T) {
	t.Parallel()
	catalog := EmbeddedCatalog()
	for _, test := range []struct{ reference, arch, sha256 string }{
		{"el7@7.9.20221112.0", "amd64", "284aab2b23d91318f169ff464bce4d53404a15a0618ceb34562838c59af4adea"},
		{"el8@8.10.20240528.3", "amd64", "32beda4ee88880fd989d2887cb2ed34ac39a1423fc85c8591a5cbd850fe0cc71"},
		{"el8@8.10.20240528.3", "arm64", "9dc4c04a521c0aa7072a12ff523403d167d79302c1b5e1b28ceab8b3e9b55de6"},
		{"el9@9.8.20260525.2", "amd64", "97fcb5f117e364a6c26a3536adc2a8f517acabeaf2a0ece30330f16753e7b6dd"},
		{"el9@9.8.20260525.2", "arm64", "28628f3ee93d35b0c21b2e53d568817380f9764ae4b89f0eeb0bde9d503c313b"},
		{"el10@10.2.20260525.0", "amd64", "9fc9e9ff16888bb68ac39b0392e25c9c92684d50c85f1cce6ab549363bbc4b48"},
		{"el10@10.2.20260525.0", "arm64", "457c8375e19496f43a25c4a6169fa11237536c53cef6f85a20ea3c5a751aa0f5"},
		{"d12@20261026.2643.1", "amd64", "57b86ed2748fe41126ce9bdb48af5f289d9a10fb69e1bee4fb363c1649164dad"},
		{"d12@20261026.2643.1", "arm64", "73bf46a766747d7647263c917065ae218f0334e60a78b92c64bc950cbf5cab76"},
		{"d13@20261103.2651.1", "amd64", "3d23da279db3b16c4057d35ba7bce5a4c4a56c94467c50f62e39257e58b45584"},
		{"d13@20261103.2651.1", "arm64", "24e2fb8bf997e3e0b4e4c429081a161eed3611f7bc5c2a75ddbbca43f98fb474"},
		{"d13@20261130.2678.1", "amd64", "d6ec89880401a1d38f24be592c16a0e8f6e54256565d648f2e587d45a5411e31"},
		{"d13@20261130.2678.1", "arm64", "41b1ffc987e204ef7238f5dba673972f6db3b4ec96dda1cc744adedc1b675a80"},
		{"u26@20261108.0.1", "amd64", "cd35b7f4ff9cd15a5adcd181cd7078b0c84d71d7cb8e249373ff99ae8c503c8e"},
		{"u26@20261108.0.1", "arm64", "5049ade4e59f2139b489ecd76afd4aedaaa3d539caaec6300b427927416c616b"},
		{"d12@20261130.2678.1", "amd64", "e7f6298a3f241aa9f986b316b467c2d68a8c405c5516347dc7790a5e781c06e4"},
		{"d12@20261130.2678.1", "arm64", "7a864eb40369dfa85f51474365a548e7d88a5cf90dfeff05460956f9fdbe1656"},
		{"d13@20261208.2686.1", "amd64", "fac45a0613f0fde288880373ba3b3464249f44e276b0170fb9add9796dca9814"},
		{"d13@20261208.2686.1", "arm64", "4aedce5f4298e73bc3dfc98e5a7e3b6aebf43c919cbbef16c39ec5c1d64c199a"},
		{"u22@20261020.0.1", "amd64", "c321f1fee530ceabf505d4b7b06398527d7ace4acc5e8a0ce73f35d4e56511f1"},
		{"u22@20261020.0.1", "arm64", "501de7321ba8b9e63dd930e6d2137b67d52ac722257c56c361979d9ba2946393"},
		{"u24@20261017.0.1", "amd64", "84c5d706bd6077cebd2738fcdc67bdc9e41e7f2c37f62b3b578f0c9448308937"},
		{"u24@20261017.0.1", "arm64", "128cb37a18174c14f1976d752ce27cf9d284802efcb1fc0e730f0abb456cb06f"},
		{"u26@20261016.0.1", "amd64", "87982ec7e107dcd00367aaa5d15a1a08f8d2babb7e58cc3142fd168725b73c10"},
		{"u26@20261016.0.1", "arm64", "ac9634f0ff07d16531868200cef46cda087f3088d4433a5c6510d3e238b3f00f"},
		{"d12@20261209.2687.1", "amd64", "5e95e698598aec4cbba6b3791711a72b50d61b78a5438172141296bbcb45ab7f"},
		{"d12@20261209.2687.1", "arm64", "162ae2fa40afa9d1232eb588f058fb3a65553b4c3ef4e59afeda8f9fe447a86e"},
		{"d13@20261209.2687.1", "amd64", "2a2fdb123eb31a44047a16fcecfeb210ed598dc4381ba75f3dbadce25da4d5b7"},
		{"d13@20261209.2687.1", "arm64", "d3a9e2069ba0910185b0a5e1156d344989cdcee339d14b05d8f8deb4eb165a2a"},
		{"u22@20261109.0.1", "amd64", "aaf993c0e192891e7e74a38394baaf4ec188e74f6d0393def5951640c4e8b192"},
		{"u22@20261109.0.1", "arm64", "1d343b80f9a5a0dc6a0bceae9ab8f7b768f7e6faaa10a33bdb83c22b34d08019"},
		{"u26@20261129.0.1", "amd64", "be0bcae415ccb3e79415afee9e4589a789d65dccfd14a31f92fe634531bbaf00"},
		{"u26@20261129.0.1", "arm64", "480d00757d92edfe777264ce4d016850f2b549b555c6b9e9d82ccccea0bcd92a"},
	} {
		entry, err := catalog.Entry(test.reference, test.arch)
		if err != nil || entry.SHA256 != test.sha256 || entry.Channel != "" {
			t.Errorf("pinned image %s/%s = %#v, %v", test.reference, test.arch, entry, err)
		}
	}
}
