package logic

import (
	"os/exec"
	"strings"
	"testing"
)

func TestCronScriptTemplateKeepsSingleQuotes(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	content := "echo 'a b'\nawk '{print $1}' /etc/hostname\necho it's"
	script, err := Cron{}.scriptTemplate(&scriptTemplateParams{
		Container:     "web",
		ScriptName:    "web-1.sh",
		ScriptContent: content,
		EntryShell:    "/bin/sh",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Replace docker with a stub that prints the script passed to "sh -c"
	// inside the container, then let the host shell parse the command.
	out, err := exec.Command(sh, "-c", `docker() { printf '%s' "$5"; }; `+script).CombinedOutput()
	if err != nil {
		t.Fatalf("host shell failed: %v\n%s", err, out)
	}
	want := "cat > /web-1.sh << \"EOF\"\n" + content + "\nEOF\nchmod +x /web-1.sh\n/web-1.sh\nrm -f /web-1.sh"
	if got := strings.TrimRight(string(out), "\n"); got != want {
		t.Fatalf("container script mismatch\ngot:\n%s\nwant:\n%s", got, want)
	}
}
