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
// requires for the sample revision.
func TestSamples(t *testing.T) {
	doc := &agreementsv1alpha1.Document{}
	readSample(t, "document.yaml", doc)
	rev := &agreementsv1alpha1.DocumentRevision{}
	readSample(t, "documentrevision.yaml", rev)
	acc := &agreementsv1alpha1.DocumentAcceptance{}
	readSample(t, "documentacceptance.yaml", acc)

	newCELValidator(t, "documents").expect(t, "document", doc, nil, "")
	newCELValidator(t, "documentrevisions").expect(t, "revision", rev, nil, "")
	newCELValidator(t, "documentacceptances").expect(t, "acceptance", acc, nil, "")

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
