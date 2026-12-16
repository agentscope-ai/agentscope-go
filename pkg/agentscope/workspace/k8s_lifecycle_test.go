package workspace

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestK8sWorkspaceCleanup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("kubectl fixture requires /bin/sh")
	}
	// Only the stub is on PATH. Never reach a developer's kubectl or cluster.
	const stub = `#!/bin/sh
case "$*" in
  *"get pvc "*) if [ "$PVC" = existing ]; then echo persistentvolumeclaim/data; fi ;;
  *"get pod "*) if [ "$POD" = existing ]; then echo Running; fi ;;
  *"create -f -"*)
    manifest=$(/bin/cat)
    case "$manifest" in
      *PersistentVolumeClaim*) echo pvc-uid ;;
      *) if [ "$POD" = conflict ]; then echo AlreadyExists >&2; exit 1; fi; echo pod-uid ;;
    esac ;;
  *"wait --for=condition=Ready"*) if [ "$FAIL" = ready ]; then echo NotReady >&2; exit 1; fi ;;
  *" delete "*)
    echo "$* $(/bin/cat)" >> "$LOG"
    if [ "$FAIL" = delete ]; then echo Forbidden >&2; exit 1; fi ;;
  *"wait --for=delete"*) if [ "$FAIL" = wait ]; then echo Timeout >&2; exit 1; fi ;;
  *) echo "unexpected command: $*" >&2; exit 1 ;;
esac
`
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	for _, tc := range []struct {
		name, pod, pvc, fail, wantErr string
		deletePod, deletePVC          bool
	}{
		{"reuse both", "existing", "existing", "", "", false, false},
		{"reuse PVC", "", "existing", "", "", true, false},
		{"reuse pod", "existing", "", "", "", false, true},
		{"creation conflict", "conflict", "", "", "AlreadyExists", false, true},
		{"readiness rollback", "", "", "ready", "NotReady", true, true},
		{"rollback with borrowed PVC", "", "existing", "ready", "NotReady", true, false},
		{"delete denied", "", "", "delete", "Forbidden", true, true},
		{"retry wait", "", "", "wait", "Timeout", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "calls")
			t.Setenv("LOG", log)
			t.Setenv("POD", tc.pod)
			t.Setenv("PVC", tc.pvc)
			t.Setenv("FAIL", tc.fail)
			ws, err := NewK8sWorkspace(&K8sConfig{Namespace: "fixture", PodName: "demo", PVCName: "data"})
			if tc.fail == "ready" || tc.pod == "conflict" {
				if ws != nil {
					t.Fatal("expected setup to fail")
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				err = ws.Close()
				if tc.fail != "delete" {
					t.Setenv("FAIL", "")
					if retryErr := ws.Close(); retryErr != nil {
						t.Fatal(retryErr)
					}
				}
			}
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("expected %q, got %v", tc.wantErr, err)
			}
			calls, readErr := os.ReadFile(log)
			if readErr != nil && !os.IsNotExist(readErr) {
				t.Fatal(readErr)
			}
			var want []string
			if tc.deletePod {
				want = append(want, "pods/demo pod-uid")
			}
			if tc.deletePVC {
				want = append(want, "persistentvolumeclaims/data pvc-uid")
			}
			lines := strings.Split(strings.TrimSpace(string(calls)), "\n")
			if len(calls) == 0 {
				lines = nil
			}
			if len(lines) != len(want) {
				t.Fatalf("expected %d deletes, got %s", len(want), calls)
			}
			for i, v := range want {
				target, uid, _ := strings.Cut(v, " ")
				if !strings.Contains(lines[i], "/api/v1/namespaces/fixture/"+target+" ") || !strings.Contains(lines[i], `"preconditions":{"uid":"`+uid+`"}`) {
					t.Errorf("expected %s, got %s", v, lines[i])
				}
			}
		})
	}
}
