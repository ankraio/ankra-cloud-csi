package driver

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	checkedVolume = "01a25f95-37f7-7446-8765-c5884f38db9a"
	checkedServer = "01a2550f-4759-7be7-87cf-0abd1b133a4c"
)

// fakeKubernetes answers GET requests by path and continue token, and refuses every other request.
func fakeKubernetes(t *testing.T, answers map[string]string) *KubernetesAttachments {
	t.Helper()
	tokenFile := filepath.Join(t.TempDir(), "token")
	if writeError := os.WriteFile(tokenFile, []byte("token-1\n"), 0o600); writeError != nil {
		t.Fatal(writeError)
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		answer, isKnown := answers[request.URL.Path+request.URL.Query().Get("continue")]
		if !isKnown || request.Method != http.MethodGet || request.Header.Get("Authorization") != "Bearer token-1" {
			http.Error(writer, "refused "+request.URL.String(), http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(writer, answer)
	}))
	t.Cleanup(server.Close)
	return NewKubernetesAttachments(server.URL+"/", tokenFile, server.Client())
}

func persistentVolumeJSON(name string, driverName string, handle string) string {
	return `{"metadata":{"name":"` + name + `"},"spec":{"csi":{"driver":"` + driverName + `","volumeHandle":"` + handle + `"}}}`
}

func TestReasonToKeepAttached(t *testing.T) {
	const (
		volumes = "/api/v1/persistentvolumes"
		nodes   = "/apis/storage.k8s.io/v1/csinodes"
		node    = "/api/v1/nodes/worker-1"
	)
	released := persistentVolumeJSON("pvc-released", Name, checkedVolume)
	registered := `{"items":[{"metadata":{"name":"worker-0"},"spec":{"drivers":null}},{"metadata":{"name":"worker-1"},"spec":{"drivers":[
{"name":"other.csi.example","nodeID":"worker-1"},{"name":"` + Name + `","nodeID":"` + checkedServer + `"}]}}]}`
	unique := "kubernetes.io/csi/" + Name + "^"
	for _, scenario := range []struct {
		name       string
		answers    map[string]string
		wantReason string
		wantError  string
	}{
		{name: "nothing uses it", answers: map[string]string{
			volumes: `{"items":[` + released + `,{"metadata":{"name":"nfs"},"spec":{}},` +
				persistentVolumeJSON("same-id", "other.csi.example", checkedVolume) + `]}`,
			nodes: registered,
			node:  `{"status":{"volumesInUse":["` + unique + `another"],"volumesAttached":[{"name":"` + unique + `another"}]}}`,
		}},
		{name: "a second PersistentVolume names it", wantReason: "pvc-released, restored all name it", answers: map[string]string{
			volumes:            `{"metadata":{"continue":"page-2"},"items":[` + released + `]}`,
			volumes + "page-2": `{"items":[` + persistentVolumeJSON("restored", Name, checkedVolume) + `]}`,
			nodes:              registered,
			node:               `{"status":{}}`,
		}},
		{name: "the server is not a node of this cluster", wantReason: "not a node of this cluster", answers: map[string]string{
			volumes: `{"items":[` + released + `]}`,
			nodes: `{"items":[{"metadata":{"name":"worker-0"},"spec":{"drivers":[{"name":"other.csi.example","nodeID":"` +
				checkedServer + `"}]}}]}`,
		}},
		{name: "two nodes name the server", wantReason: "worker-1, worker-2 all name that server", answers: map[string]string{
			volumes: `{"items":[]}`,
			nodes: `{"items":[{"metadata":{"name":"worker-1"},"spec":{"drivers":[{"name":"` + Name + `","nodeID":"` + checkedServer +
				`"}]}},{"metadata":{"name":"worker-2"},"spec":{"drivers":[{"name":"` + Name + `","nodeID":"` + checkedServer + `"}]}}]}`,
			node: `{"status":{}}`,
		}},
		{name: "the node reports it in use", wantReason: "worker-1 reports it in use", answers: map[string]string{
			volumes: `{"items":[]}`, nodes: registered,
			node: `{"status":{"volumesInUse":["` + unique + checkedVolume + `"]}}`,
		}},
		{name: "the node reports it attached", wantReason: "worker-1 reports it attached", answers: map[string]string{
			volumes: `{"items":[]}`, nodes: registered,
			node: `{"status":{"volumesAttached":[{"name":"` + unique + checkedVolume + `"}]}}`,
		}},
		{name: "PersistentVolumes cannot be read", wantError: "403", answers: map[string]string{nodes: registered, node: `{}`}},
		{name: "CSINodes cannot be read", wantError: "403", answers: map[string]string{volumes: `{"items":[]}`, node: `{}`}},
		{name: "the node cannot be read", wantError: "403", answers: map[string]string{volumes: `{"items":[]}`, nodes: registered}},
		{name: "an answer is not JSON", wantError: "decode the answer", answers: map[string]string{volumes: `<html>`}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			reason, checkError := fakeKubernetes(t, scenario.answers).ReasonToKeepAttached(context.Background(), checkedVolume, checkedServer)
			if scenario.wantError != "" {
				if checkError == nil || !strings.Contains(checkError.Error(), scenario.wantError) || reason != "" {
					t.Fatalf("reason %q, error %v; want an error with %q", reason, checkError, scenario.wantError)
				}
				return
			}
			if checkError != nil || !strings.Contains(reason, scenario.wantReason) || (scenario.wantReason == "") != (reason == "") {
				t.Fatalf("reason %q, error %v; want %q", reason, checkError, scenario.wantReason)
			}
		})
	}
}
