package driver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// AttachmentChecker says whether the driver may detach a storage the API calls attached and Kubernetes asked to delete.
type AttachmentChecker interface {
	// ReasonToKeepAttached answers why the storage has to stay on the server, or "" when nothing in this cluster uses
	// it there. An error says it could not tell, which is no permission either.
	ReasonToKeepAttached(ctx context.Context, volumeID string, serverID string) (string, error)
}

// ErrNotInCluster says the driver does not run in a Kubernetes pod.
var ErrNotInCluster = errors.New("not in a Kubernetes pod: KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT are not set")

const (
	serviceAccountDirectory = "/var/run/secrets/kubernetes.io/serviceaccount"
	persistentVolumesPath   = "/api/v1/persistentvolumes"
	nodesPath               = "/api/v1/nodes/"
	csiNodesPath            = "/apis/storage.k8s.io/v1/csinodes"
	kubernetesPageSize      = 500
	kubernetesTimeout       = 30 * time.Second
	maximumErrorBodyBytes   = 512
)

// KubernetesAttachments is the AttachmentChecker that reads the Kubernetes API with the pod's service account token.
// The service account is the sidecars', whose ClusterRole reads PersistentVolumes, Nodes and CSINodes already.
type KubernetesAttachments struct {
	server    string
	tokenFile string
	client    *http.Client
}

// NewInClusterAttachments reads the cluster the driver runs in, with its service account. It answers ErrNotInCluster
// outside a pod.
func NewInClusterAttachments() (*KubernetesAttachments, error) {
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
	return NewKubernetesAttachments("https://"+net.JoinHostPort(host, port), filepath.Join(serviceAccountDirectory, "token"),
		&http.Client{Transport: transport, Timeout: kubernetesTimeout}), nil
}

// NewKubernetesAttachments reads the Kubernetes API at server, with the bearer token in tokenFile, which it reads again
// for every request: the kubelet rotates it.
func NewKubernetesAttachments(server string, tokenFile string, client *http.Client) *KubernetesAttachments {
	return &KubernetesAttachments{server: strings.TrimRight(server, "/"), tokenFile: tokenFile, client: client}
}

// ReasonToKeepAttached lets a storage go only when all of this holds:
//   - one PersistentVolume at most names it. The external-provisioner looks for VolumeAttachments by the name of the
//     PersistentVolume it deletes, so it does not see a second one, such as a restored copy, that a pod uses.
//   - the server is one node of this cluster. A storage on any other server is in use by something this cluster cannot
//     see: another cluster, or a person who attached it.
//   - that node reports the storage neither attached nor in use.
func (attachments *KubernetesAttachments) ReasonToKeepAttached(ctx context.Context, volumeID string, serverID string) (string, error) {
	names, volumesError := attachments.persistentVolumesOf(ctx, volumeID)
	if volumesError != nil {
		return "", volumesError
	}
	if len(names) > 1 {
		return "the PersistentVolumes " + strings.Join(names, ", ") + " all name it", nil
	}
	nodeNames, nodesError := attachments.nodesOf(ctx, serverID)
	if nodesError != nil {
		return "", nodesError
	}
	if len(nodeNames) == 0 {
		return "that server is not a node of this cluster", nil
	}
	if len(nodeNames) > 1 {
		return "the nodes " + strings.Join(nodeNames, ", ") + " all name that server", nil
	}
	nodeName := nodeNames[0]
	var node struct {
		Status struct {
			VolumesInUse    []string `json:"volumesInUse"`
			VolumesAttached []struct {
				Name string `json:"name"`
			} `json:"volumesAttached"`
		} `json:"status"`
	}
	if readError := attachments.get(ctx, nodesPath+url.PathEscape(nodeName), &node); readError != nil {
		return "", readError
	}
	uniqueName := "kubernetes.io/csi/" + Name + "^" + volumeID
	if slices.Contains(node.Status.VolumesInUse, uniqueName) {
		return "node " + nodeName + " reports it in use", nil
	}
	for _, attached := range node.Status.VolumesAttached {
		if attached.Name == uniqueName {
			return "node " + nodeName + " reports it attached", nil
		}
	}
	return "", nil
}

func (attachments *KubernetesAttachments) persistentVolumesOf(ctx context.Context, volumeID string) ([]string, error) {
	type persistentVolume struct {
		Metadata objectMetadata `json:"metadata"`
		Spec     struct {
			CSI *struct {
				Driver       string `json:"driver"`
				VolumeHandle string `json:"volumeHandle"`
			} `json:"csi"`
		} `json:"spec"`
	}
	var names []string
	listError := listKubernetes(ctx, attachments, persistentVolumesPath, func(item persistentVolume) {
		if item.Spec.CSI != nil && item.Spec.CSI.Driver == Name && item.Spec.CSI.VolumeHandle == volumeID {
			names = append(names, item.Metadata.Name)
		}
	})
	return names, listError
}

// nodesOf answers the names of the nodes whose node plugin registered serverID.
func (attachments *KubernetesAttachments) nodesOf(ctx context.Context, serverID string) ([]string, error) {
	type csiNode struct {
		Metadata objectMetadata `json:"metadata"`
		Spec     struct {
			Drivers []struct {
				Name   string `json:"name"`
				NodeID string `json:"nodeID"`
			} `json:"drivers"`
		} `json:"spec"`
	}
	var names []string
	listError := listKubernetes(ctx, attachments, csiNodesPath, func(item csiNode) {
		for _, registered := range item.Spec.Drivers {
			if registered.Name == Name && registered.NodeID == serverID {
				names = append(names, item.Metadata.Name)
			}
		}
	})
	return names, listError
}

type objectMetadata struct {
	Name string `json:"name"`
}

// listKubernetes gives every object of the collection at path to visit, a page at a time.
func listKubernetes[Item any](ctx context.Context, attachments *KubernetesAttachments, path string, visit func(Item)) error {
	continueToken := ""
	for {
		query := url.Values{"limit": {strconv.Itoa(kubernetesPageSize)}}
		if continueToken != "" {
			query.Set("continue", continueToken)
		}
		var page struct {
			Metadata struct {
				Continue string `json:"continue"`
			} `json:"metadata"`
			Items []Item `json:"items"`
		}
		if readError := attachments.get(ctx, path+"?"+query.Encode(), &page); readError != nil {
			return readError
		}
		for _, item := range page.Items {
			visit(item)
		}
		if page.Metadata.Continue == "" {
			return nil
		}
		continueToken = page.Metadata.Continue
	}
}

func (attachments *KubernetesAttachments) get(ctx context.Context, path string, answer any) error {
	request, requestError := http.NewRequestWithContext(ctx, http.MethodGet, attachments.server+path, nil)
	if requestError != nil {
		return fmt.Errorf("read %s from Kubernetes: %w", path, requestError)
	}
	token, tokenError := os.ReadFile(attachments.tokenFile)
	if tokenError != nil {
		return fmt.Errorf("read the service account token: %w", tokenError)
	}
	request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	request.Header.Set("Accept", "application/json")
	response, callError := attachments.client.Do(request)
	if callError != nil {
		return fmt.Errorf("read %s from Kubernetes: %w", path, callError)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(response.Body, maximumErrorBodyBytes))
		return fmt.Errorf("read %s from Kubernetes: %s: %s", path, response.Status, strings.TrimSpace(string(body)))
	}
	if decodeError := json.NewDecoder(response.Body).Decode(answer); decodeError != nil {
		return fmt.Errorf("read %s from Kubernetes: decode the answer: %w", path, decodeError)
	}
	return nil
}
