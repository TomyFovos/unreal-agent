package permission

import "testing"

func TestRecursiveSearch(t *testing.T) {
	for _, line := range []string{
		"find /home/agent -type f -name go.mod 2>/dev/null | head -20",
		"grep -rl thing /home/agent/workspace",
		"cd src && /usr/bin/grep -RIEn 'foo|bar' . | cut -c1-80",
		"grep --recursive thing . || true",
		"timeout -k 3s 10s find . | head",
		"for path in src lib; do grep -rn foo $path; done",
		"rg --files | head -10; find . -type d",
	} {
		if !RecursiveSearch(line) {
			t.Errorf("missed %q", line)
		}
	}
	for _, line := range []string{
		"grep -n foo file", "echo 'find /'", "find . -delete", "find . -name '*.go' -exec echo {} +",
		"go test ./... |grep -R foo .", "grep -r xxx . && make check", "find . > index", "timeout 2m make build",
		"git commit -m 'grep -r'", "find .; git push", "rg --pre cat foo", "sed -i s/r/R/ file", "rg x | sort -o out",
		"for x in a b; do find .; touch $x; done", "find . && rm generated",
	} {
		if RecursiveSearch(line) {
			t.Errorf("misclassified %q", line)
		}
	}
}
