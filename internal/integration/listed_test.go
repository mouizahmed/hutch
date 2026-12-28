package integration

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// GitHub's machines have no second machine and no bucket.
var byHand = map[string]bool{
	"TestMachines": true, "TestRestoredLead": true, "TestRemoveABusyMachine": true, "TestDeletesFinish": true, "TestLostMachineOfCutOffCreates": true,
}

func TestGitHubRunsEveryMachineTest(t *testing.T) {
	workflow, err := os.ReadFile("../../.github/workflows/runtime.yml")
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f == "listed_test.go" {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(`(?m)^func (Test\w+)\(t \*testing\.T\)`).FindAllSubmatch(src, -1) {
			name := string(m[1])
			if !byHand[name] && !regexp.MustCompile(`\b`+name+`\b`).Match(workflow) {
				t.Errorf("%s in %s isn't in a part of .github/workflows/runtime.yml, so no pull request runs it", name, f)
			}
		}
	}
}
