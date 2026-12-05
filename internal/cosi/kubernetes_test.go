package cosi

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func writeToken(t *testing.T, path string, token string) {
	t.Helper()
	if writeError := os.WriteFile(path, []byte(token+"\n"), 0o600); writeError != nil {
		t.Fatal(writeError)
	}
}

func TestKubernetesBucketAccessesListsEveryPageWithTheCurrentToken(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeToken(t, tokenFile, "token-1")
	var mutex sync.Mutex
	var seen []string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mutex.Lock()
		defer mutex.Unlock()
		seen = append(seen, request.Header.Get("Authorization")+" "+request.URL.Query().Get("continue"))
		if request.URL.Path != "/apis/objectstorage.k8s.io/v1alpha1/bucketaccesses" || request.URL.Query().Get("limit") != "500" {
			http.Error(writer, "unexpected request "+request.URL.String(), http.StatusBadRequest)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		switch request.URL.Query().Get("continue") {
		case "":
			// The kubelet rotates the token between the pages.
			_ = os.WriteFile(tokenFile, []byte("token-2\n"), 0o600)
			_, _ = io.WriteString(writer, `{"kind":"BucketAccessList","metadata":{"continue":"page-2"},"items":[
{"metadata":{"name":"uploads","namespace":"team-a","uid":"`+accessUID+`"},"status":{"accessGranted":true,"accountID":"ba-x"}},
{"metadata":{"name":"logs","namespace":"team-b","uid":"`+otherUID+`","deletionTimestamp":"2026-12-05T12:00:00Z"}}]}`)
		case "page-2":
			_, _ = io.WriteString(writer, `{"kind":"BucketAccessList","metadata":{},"items":[{"metadata":{"uid":"`+thirdUID+`"}}]}`)
		default:
			http.Error(writer, "no such page", http.StatusGone)
		}
	}))
	t.Cleanup(server.Close)
	accesses := NewKubernetesBucketAccesses(server.URL+"/", tokenFile, server.Client())
	states, listError := accesses.ListBucketAccesses(context.Background())
	if listError != nil {
		t.Fatalf("ListBucketAccesses: %v", listError)
	}
	want := []BucketAccessState{{UID: accessUID}, {UID: otherUID, IsDeleting: true}, {UID: thirdUID}}
	if len(states) != len(want) {
		t.Fatalf("states %+v", states)
	}
	for index := range want {
		if states[index] != want[index] {
			t.Fatalf("states %+v, want %+v", states, want)
		}
	}
	mutex.Lock()
	defer mutex.Unlock()
	if len(seen) != 2 || seen[0] != "Bearer token-1 " || seen[1] != "Bearer token-2 page-2" {
		t.Fatalf("requests %q", seen)
	}
}

func TestKubernetesBucketAccessesAnswersAnErrorRatherThanAPartialList(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeToken(t, tokenFile, "token-1")
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Query().Get("continue") == "" {
			_, _ = io.WriteString(writer, `{"metadata":{"continue":"page-2"},"items":[{"metadata":{"uid":"`+accessUID+`"}}]}`)
			return
		}
		http.Error(writer, `{"kind":"Status","reason":"Expired"}`, http.StatusGone)
	}))
	t.Cleanup(server.Close)
	states, listError := NewKubernetesBucketAccesses(server.URL, tokenFile, server.Client()).ListBucketAccesses(context.Background())
	if listError == nil || states != nil || !strings.Contains(listError.Error(), "410") {
		t.Fatalf("ListBucketAccesses = %+v, %v", states, listError)
	}
	forbidden := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, `bucketaccesses.objectstorage.k8s.io is forbidden`, http.StatusForbidden)
	}))
	t.Cleanup(forbidden.Close)
	if _, forbiddenError := NewKubernetesBucketAccesses(forbidden.URL, tokenFile, forbidden.Client()).ListBucketAccesses(context.Background()); forbiddenError == nil ||
		!strings.Contains(forbiddenError.Error(), "forbidden") {
		t.Fatalf("a refused list answered %v", forbiddenError)
	}
	if _, noTokenError := NewKubernetesBucketAccesses(forbidden.URL, filepath.Join(t.TempDir(), "missing"), forbidden.Client()).ListBucketAccesses(context.Background()); noTokenError == nil {
		t.Fatal("listed without a token")
	}
}

func jwt(payload string) string {
	encode := base64.RawURLEncoding.EncodeToString
	return encode([]byte(`{"alg":"RS256","kid":"k"}`)) + "." + encode([]byte(payload)) + "." + encode([]byte("signature"))
}

func TestServiceAccountUIDReadsBoundAndSecretTokens(t *testing.T) {
	bound := jwt(`{"aud":["https://kubernetes.default.svc"],"iss":"https://kubernetes.default.svc","sub":"system:serviceaccount:kube-system:ankra-cloud-cosi",
"kubernetes.io":{"namespace":"kube-system","pod":{"name":"ankra-cloud-cosi-0","uid":"pod-uid"},"serviceaccount":{"name":"ankra-cloud-cosi","uid":"3f0c8a52-1d2e-4f30-9a4b-5c6d7e8f9a0b"}}}`)
	if uid, uidError := ServiceAccountUID(bound); uidError != nil || uid != "3f0c8a52-1d2e-4f30-9a4b-5c6d7e8f9a0b" {
		t.Fatalf("bound token: %q, %v", uid, uidError)
	}
	secret := jwt(`{"iss":"kubernetes/serviceaccount","kubernetes.io/serviceaccount/namespace":"kube-system",
"kubernetes.io/serviceaccount/service-account.name":"ankra-cloud-cosi","kubernetes.io/serviceaccount/service-account.uid":"4a1d9b63-2e3f-4a41-8b5c-6d7e8f9a0b1c"}`)
	if uid, uidError := ServiceAccountUID(secret); uidError != nil || uid != "4a1d9b63-2e3f-4a41-8b5c-6d7e8f9a0b1c" {
		t.Fatalf("Secret token: %q, %v", uid, uidError)
	}
	for _, malformed := range []string{"", "not-a-token", jwt(`{"sub":"system:anonymous"}`), "a.!!!.c", jwt(`not json`)} {
		if uid, uidError := ServiceAccountUID(malformed); uidError == nil {
			t.Errorf("ServiceAccountUID(%q) = %q", malformed, uid)
		}
	}
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeToken(t, tokenFile, bound)
	if uid, uidError := NewKubernetesBucketAccesses("https://kubernetes.invalid", tokenFile, http.DefaultClient).ServiceAccountUID(); uidError != nil ||
		uid != "3f0c8a52-1d2e-4f30-9a4b-5c6d7e8f9a0b" {
		t.Fatalf("ServiceAccountUID from the token file: %q, %v", uid, uidError)
	}
}

func TestNewInClusterBucketAccessesOutsideAPod(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	if _, inClusterError := NewInClusterBucketAccesses(); !errors.Is(inClusterError, ErrNotInCluster) {
		t.Fatalf("NewInClusterBucketAccesses = %v, want ErrNotInCluster", inClusterError)
	}
}
