package cosi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// BucketAccessState is what the driver needs to know of a BucketAccess to tell whether its key is still needed.
type BucketAccessState struct {
	UID string
	// IsDeleting says the BucketAccess has a deletion timestamp: it goes once its finalizers are removed.
	IsDeleting bool
}

// BucketAccessLister lists the cluster's BucketAccesses in every namespace. It answers the whole list or an error: the
// driver revokes the keys of the BucketAccesses missing from it.
type BucketAccessLister interface {
	ListBucketAccesses(ctx context.Context) ([]BucketAccessState, error)
}

// ErrNotInCluster says the driver does not run in a Kubernetes pod.
var ErrNotInCluster = errors.New("not in a Kubernetes pod: KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT are not set")

const (
	serviceAccountDirectory = "/var/run/secrets/kubernetes.io/serviceaccount"
	bucketAccessesPath      = "/apis/objectstorage.k8s.io/v1alpha1/bucketaccesses"
	bucketAccessPageSize    = 500
	kubernetesTimeout       = 30 * time.Second
	maximumErrorBodyBytes   = 512
)

// KubernetesBucketAccesses lists BucketAccesses from the Kubernetes API with the pod's service account token. The
// service account is the provisioner sidecar's, whose ClusterRole lists BucketAccesses already.
type KubernetesBucketAccesses struct {
	server    string
	tokenFile string
	client    *http.Client
}

// NewInClusterBucketAccesses reads BucketAccesses from the cluster the driver runs in, with its service account. It
// answers ErrNotInCluster outside a pod.
func NewInClusterBucketAccesses() (*KubernetesBucketAccesses, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, ErrNotInCluster
	}
	authority, readError := os.ReadFile(filepath.Join(serviceAccountDirectory, "ca.crt"))
	if readError != nil {
		return nil, fmt.Errorf("read the cluster's certificate authority: %w", readError)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(authority) {
		return nil, errors.New("the cluster's certificate authority file holds no certificate")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return NewKubernetesBucketAccesses("https://"+net.JoinHostPort(host, port), filepath.Join(serviceAccountDirectory, "token"),
		&http.Client{Transport: transport, Timeout: kubernetesTimeout}), nil
}

// NewKubernetesBucketAccesses reads BucketAccesses from the Kubernetes API at server, with the bearer token in
// tokenFile, which it reads again for every request: the kubelet rotates it.
func NewKubernetesBucketAccesses(server string, tokenFile string, client *http.Client) *KubernetesBucketAccesses {
	return &KubernetesBucketAccesses{server: strings.TrimRight(server, "/"), tokenFile: tokenFile, client: client}
}

// ServiceAccountUID reads the UID of the service account the driver runs as from its token.
func (accesses *KubernetesBucketAccesses) ServiceAccountUID() (string, error) {
	token, tokenError := accesses.token()
	if tokenError != nil {
		return "", tokenError
	}
	return ServiceAccountUID(token)
}

// ListBucketAccesses lists every BucketAccess of the cluster, a page at a time.
func (accesses *KubernetesBucketAccesses) ListBucketAccesses(ctx context.Context) ([]BucketAccessState, error) {
	var states []BucketAccessState
	continueToken := ""
	for {
		page, pageError := accesses.listPage(ctx, continueToken)
		if pageError != nil {
			return nil, pageError
		}
		for _, item := range page.Items {
			if item.Metadata.UID == "" {
				return nil, errors.New("list BucketAccesses: a BucketAccess has no UID")
			}
			states = append(states, BucketAccessState{UID: item.Metadata.UID, IsDeleting: item.Metadata.DeletionTimestamp != nil})
		}
		if page.Metadata.Continue == "" {
			return states, nil
		}
		continueToken = page.Metadata.Continue
	}
}

// bucketAccessList is the part of a BucketAccessList the driver reads.
type bucketAccessList struct {
	Metadata struct {
		Continue string `json:"continue"`
	} `json:"metadata"`
	Items []struct {
		Metadata struct {
			UID               string  `json:"uid"`
			DeletionTimestamp *string `json:"deletionTimestamp"`
		} `json:"metadata"`
	} `json:"items"`
}

func (accesses *KubernetesBucketAccesses) listPage(ctx context.Context, continueToken string) (bucketAccessList, error) {
	query := url.Values{"limit": {strconv.Itoa(bucketAccessPageSize)}}
	if continueToken != "" {
		query.Set("continue", continueToken)
	}
	request, requestError := http.NewRequestWithContext(ctx, http.MethodGet, accesses.server+bucketAccessesPath+"?"+query.Encode(), nil)
	if requestError != nil {
		return bucketAccessList{}, fmt.Errorf("list BucketAccesses: %w", requestError)
	}
	token, tokenError := accesses.token()
	if tokenError != nil {
		return bucketAccessList{}, tokenError
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/json")
	response, callError := accesses.client.Do(request)
	if callError != nil {
		return bucketAccessList{}, fmt.Errorf("list BucketAccesses: %w", callError)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(response.Body, maximumErrorBodyBytes))
		return bucketAccessList{}, fmt.Errorf("list BucketAccesses: %s: %s", response.Status, strings.TrimSpace(string(body)))
	}
	var page bucketAccessList
	if decodeError := json.NewDecoder(response.Body).Decode(&page); decodeError != nil {
		return bucketAccessList{}, fmt.Errorf("list BucketAccesses: decode the answer: %w", decodeError)
	}
	return page, nil
}

func (accesses *KubernetesBucketAccesses) token() (string, error) {
	content, readError := os.ReadFile(accesses.tokenFile)
	if readError != nil {
		return "", fmt.Errorf("read the service account token: %w", readError)
	}
	token := strings.TrimSpace(string(content))
	if token == "" {
		return "", errors.New("the service account token file is empty")
	}
	return token, nil
}

// ServiceAccountUID reads the UID of the service account a Kubernetes service account token was issued to. It does not
// verify the token: the driver reads its own, which the kubelet mounted. A bound token holds the UID in the claim
// `kubernetes.io` `serviceaccount` `uid`; a token from a service account Secret in
// `kubernetes.io/serviceaccount/service-account.uid`.
func ServiceAccountUID(token string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", errors.New("the service account token is not a JSON web token")
	}
	payload, decodeError := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if decodeError != nil {
		return "", fmt.Errorf("decode the service account token: %w", decodeError)
	}
	var claims struct {
		Kubernetes struct {
			ServiceAccount struct {
				UID string `json:"uid"`
			} `json:"serviceaccount"`
		} `json:"kubernetes.io"`
		SecretTokenUID string `json:"kubernetes.io/serviceaccount/service-account.uid"`
	}
	if unmarshalError := json.Unmarshal(payload, &claims); unmarshalError != nil {
		return "", fmt.Errorf("decode the service account token's claims: %w", unmarshalError)
	}
	uid := claims.Kubernetes.ServiceAccount.UID
	if uid == "" {
		uid = claims.SecretTokenUID
	}
	if uid == "" {
		return "", errors.New("the service account token names no service account UID")
	}
	return uid, nil
}
