package v1alpha1

import (
	"strings"
	"testing"
)

func TestContentHash(t *testing.T) {
	// SHA-256 of the empty string and of "abc" are standard test vectors.
	cases := map[string]string{
		"":    "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		"abc": "sha256:ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
	}
	for data, want := range cases {
		if got := ContentHash(data); got != want {
			t.Errorf("ContentHash(%q) = %q, want %q", data, got, want)
		}
	}
	if ContentHash("a\n") == ContentHash("a\r\n") {
		t.Error("ContentHash normalized line endings; it must hash the bytes as given")
	}
}

func TestAcceptanceName(t *testing.T) {
	user := SubjectReference{APIGroup: "iam.miloapis.com", Kind: "User", Name: "u1"}
	org := SubjectReference{APIGroup: "resourcemanager.miloapis.com", Kind: "Organization", Name: "u1"}

	name := AcceptanceName("terms-of-service-v2-0-0", user, "u1")
	// SHA-256("iam.miloapis.com/User/u1/u1") starts with these 10 characters.
	if want := "terms-of-service-v2-0-0-" + ContentHash("iam.miloapis.com/User/u1/u1")[len(ContentHashPrefix):][:10]; name != want {
		t.Errorf("AcceptanceName = %q, want %q", name, want)
	}
	if suffix := strings.TrimPrefix(name, "terms-of-service-v2-0-0-"); len(suffix) != 10 {
		t.Errorf("hash suffix %q has length %d, want 10", suffix, len(suffix))
	}
	if AcceptanceName("terms-of-service-v2-0-0", user, "u1") != name {
		t.Error("AcceptanceName isn't deterministic")
	}

	distinct := map[string]string{
		"other subject kind": AcceptanceName("terms-of-service-v2-0-0", org, "u1"),
		"other accepter":     AcceptanceName("terms-of-service-v2-0-0", user, "u2"),
		"other revision":     AcceptanceName("terms-of-service-v3-0-0", user, "u1"),
	}
	for what, other := range distinct {
		if other == name {
			t.Errorf("%s gave the same name %q", what, name)
		}
	}
}
