package v1alpha1_test

import (
	"os"
	"testing"

	"sigs.k8s.io/yaml"

	agreementsv1alpha1 "go.miloapis.com/milo/pkg/apis/agreements/v1alpha1"
)

const sampleDir = "../../../../config/samples/agreements/v1alpha1/"

func readSample(t *testing.T, file string, into interface{}) {
	t.Helper()
	raw, err := os.ReadFile(sampleDir + file)
	if err != nil {
		t.Fatalf("read sample %s: %v", file, err)
	}
	if err := yaml.UnmarshalStrict(raw, into); err != nil {
		t.Fatalf("decode sample %s: %v", file, err)
	}
}

// TestSamples checks that the shipped samples pass the CRD rules, and that
// the sample acceptance carries the name and content hash the server
// requires for the sample revision. It also pins who owes each sample: the
// Terms list only Organization and the Privacy Policy only User, so copying a
// sample doesn't make every user and every organization owe it.
func TestSamples(t *testing.T) {
	doc := &agreementsv1alpha1.Document{}
	readSample(t, "document.yaml", doc)
	rev := &agreementsv1alpha1.DocumentRevision{}
	readSample(t, "documentrevision.yaml", rev)
	acc := &agreementsv1alpha1.DocumentAcceptance{}
	readSample(t, "documentacceptance.yaml", acc)

	privacyDoc := &agreementsv1alpha1.Document{}
	readSample(t, "privacy-policy-document.yaml", privacyDoc)
	privacyRev := &agreementsv1alpha1.DocumentRevision{}
	readSample(t, "privacy-policy-documentrevision.yaml", privacyRev)

	documents, revisions := newCELValidator(t, "documents"), newCELValidator(t, "documentrevisions")
	documents.expect(t, "document", doc, nil, "")
	documents.expect(t, "privacy document", privacyDoc, nil, "")
	revisions.expect(t, "revision", rev, nil, "")
	revisions.expect(t, "privacy revision", privacyRev, nil, "")
	newCELValidator(t, "documentacceptances").expect(t, "acceptance", acc, nil, "")

	for _, s := range []struct {
		doc  *agreementsv1alpha1.Document
		rev  *agreementsv1alpha1.DocumentRevision
		kind agreementsv1alpha1.SubjectKind
	}{
		{doc, rev, agreementsv1alpha1.SubjectKind{APIGroup: "resourcemanager.miloapis.com", Kind: "Organization"}},
		{privacyDoc, privacyRev, agreementsv1alpha1.SubjectKind{APIGroup: "iam.miloapis.com", Kind: "User"}},
	} {
		if s.rev.Spec.DocumentRef.Name != s.doc.Name {
			t.Errorf("revision %s belongs to %q, want the sample document %q", s.rev.Name, s.rev.Spec.DocumentRef.Name, s.doc.Name)
		}
		if kinds := s.rev.Spec.ExpectedSubjectKinds; len(kinds) != 1 || kinds[0] != s.kind {
			t.Errorf("revision %s lists subject kinds %v, want only %v", s.rev.Name, kinds, s.kind)
		}
	}

	if got := (agreementsv1alpha1.SubjectKind{APIGroup: acc.Spec.SubjectRef.APIGroup, Kind: acc.Spec.SubjectRef.Kind}); got != rev.Spec.ExpectedSubjectKinds[0] {
		t.Errorf("acceptance subject kind = %v, want %v, the kind the sample revision lists", got, rev.Spec.ExpectedSubjectKinds[0])
	}
	if acc.Spec.DocumentRevisionRef.Name != rev.Name || acc.Spec.DocumentRevisionRef.Version != rev.Spec.Version {
		t.Errorf("acceptance refers to %s %s, want the sample revision %s %s",
			acc.Spec.DocumentRevisionRef.Name, acc.Spec.DocumentRevisionRef.Version, rev.Name, rev.Spec.Version)
	}
	if want := agreementsv1alpha1.ContentHash(rev.Spec.Content.Data); acc.Spec.DocumentRevisionRef.ContentHash != want {
		t.Errorf("acceptance contentHash = %s, want %s", acc.Spec.DocumentRevisionRef.ContentHash, want)
	}
	if want := agreementsv1alpha1.AcceptanceName(rev.Name, acc.Spec.SubjectRef, acc.Spec.AccepterRef.Name); acc.Name != want {
		t.Errorf("acceptance name = %s, want %s", acc.Name, want)
	}
}
