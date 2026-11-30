// Package cloud is the narrow slice of the Ankra Cloud public API the drivers need: storages (volumes), their
// snapshots, servers and operations for the CSI driver, and object storage (objectstorage.go) for the COSI driver. The
// CSI driver depends only on the API interface; Client implements it with the generated client in internal/ankraapi
// and, for the operations that client does not have yet, with thin HTTP calls (pending.go). Tests use cloudfake.
package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/ankraio/ankra-cloud-csi/internal/ankraapi"
)

// DeviceSerialLength is how many characters of a storage id make up the virtio serial of its disk in the guest
// (`/dev/disk/by-id/virtio-<serial>`).
const DeviceSerialLength = 20

// Storage states the driver reacts to.
const (
	StorageStateCreating    = "creating"
	StorageStateOnline      = "online"
	StorageStateMaintenance = "maintenance"
	StorageStateError       = "error"
	StorageStateDeleting    = "deleting"
	StorageStateDeleted     = "deleted"
)

// Operation statuses.
const (
	OperationStatusPending   = "pending"
	OperationStatusRunning   = "running"
	OperationStatusSucceeded = "succeeded"
	OperationStatusFailed    = "failed"
	OperationStatusCancelled = "cancelled"
)

// Volume is an Ankra Cloud storage as the driver sees it.
type Volume struct {
	ID            string
	Zone          string
	Title         string
	Tier          string
	State         string
	SizeGibibytes int64
	// ServerID is the server the storage is attached to, empty when it is detached.
	ServerID string
	// DeviceSerial is the virtio serial the guest sees; DeviceSerialFor(ID) when the API does not report one.
	DeviceSerial string
	// ActiveOperationID is the operation currently working on the storage, if any.
	ActiveOperationID string
	CreatedAt         time.Time
}

// Snapshot is a point-in-time copy of a storage.
type Snapshot struct {
	ID            string
	StorageID     string
	Zone          string
	Title         string
	State         string
	SizeGibibytes int64
	CreatedAt     time.Time
}

// IsReady reports whether a volume can be created from the snapshot.
func (snapshot Snapshot) IsReady() bool {
	return snapshot.State == StorageStateOnline || snapshot.State == "available" || snapshot.State == "ready"
}

// Server is the part of a server the driver reads: its identity, zone and power state.
type Server struct {
	ID    string
	Zone  string
	State string
}

// Operation is an asynchronous change the API is carrying out.
type Operation struct {
	ID string
	// Kind is the OperationKind, for example storage.attach.
	Kind   string
	Status string
	Step   string
	Error  string
	// ServerID and StorageID are the server and the storage the operation works on, empty when it has none.
	ServerID  string
	StorageID string
}

// The storage moves. The API runs any number of them on one server at once (ankra-cloud migration 0201), each storage
// still alone in its own operation.
const (
	OperationKindStorageAttach = "storage.attach"
	OperationKindStorageDetach = "storage.detach"
)

// HoldsServer reports whether the operation has its server to itself: every operation that names a server except a
// storage move (start, stop, reboot, resize, rebuild, relocate, ...). While one is active, the API refuses an attach or
// detach on that server with 409; it never refuses one because of another storage move.
func (operation Operation) HoldsServer() bool {
	return operation.ServerID != "" && operation.Kind != OperationKindStorageAttach &&
		operation.Kind != OperationKindStorageDetach
}

// IsFinished reports whether the operation reached a final status.
func (operation Operation) IsFinished() bool {
	switch operation.Status {
	case OperationStatusSucceeded, OperationStatusFailed, OperationStatusCancelled:
		return true
	}
	return false
}

// CreateVolumeRequest creates an empty storage, a clone of a storage, or a storage from a snapshot. At most one
// source is set.
type CreateVolumeRequest struct {
	Zone  string
	Title string
	// Tier is empty for the zone's default storage tier.
	Tier             string
	SizeGibibytes    int64
	SourceStorageID  string
	SourceSnapshotID string
	// PlacementServerID puts a local-nvme storage on the compute node that runs this server; other tiers ignore it.
	PlacementServerID string
	// Labels are sent once storages carry labels; until then the title is the driver's idempotency key.
	Labels map[string]string
}

// TierCapacity is how much new storage of one tier the API takes next to a server (get_server_storage_capacity).
type TierCapacity struct {
	Tier string
	// MaximumGibibytes is the largest new storage of the tier, placed next to the server, that the API takes now; 0
	// when it takes none.
	MaximumGibibytes int64
	// AvailableGibibytes is the room for all new storages of the tier next to the server together when the API limits
	// it per node: what the Ankra Local pool of the server's compute node still takes. nil when the API does not limit
	// the tier per node (Ceph tiers, a pool not reported yet, a tier the zone takes no new storage of anywhere).
	AvailableGibibytes *int64
	// Refusal is the error the API answers a new storage of the tier next to the server with now; empty while it takes
	// one.
	Refusal string
}

// StorageCapacity is the new storage each tier takes next to one server.
type StorageCapacity struct {
	ServerID string
	Zone     string
	// DefaultTier is the tier a storage created without one gets in the server's zone.
	DefaultTier string
	Tiers       []TierCapacity
}

// Tier returns the capacity of the named tier; false when the API does not know the tier.
func (capacity StorageCapacity) Tier(name string) (TierCapacity, bool) {
	for _, tier := range capacity.Tiers {
		if tier.Tier == name {
			return tier, true
		}
	}
	return TierCapacity{}, false
}

// API is every call the driver makes. Errors from the API are *ankraapi.Error, so StatusCode tells them apart.
type API interface {
	ListVolumes(ctx context.Context) ([]Volume, error)
	GetVolume(ctx context.Context, volumeID string) (Volume, error)
	CreateVolume(ctx context.Context, request CreateVolumeRequest) (Volume, Operation, error)
	DeleteVolume(ctx context.Context, volumeID string) (Operation, error)
	// AttachVolume hot-plugs the storage into a running (or stopped) server.
	AttachVolume(ctx context.Context, volumeID string, serverID string) (Operation, error)
	// DetachVolume hot-unplugs the storage from its server.
	DetachVolume(ctx context.Context, volumeID string) (Operation, error)
	// ResizeVolume grows the storage, online when it is attached to a running server.
	ResizeVolume(ctx context.Context, volumeID string, sizeGibibytes int64) (Operation, error)

	CreateSnapshot(ctx context.Context, volumeID string, title string) (Snapshot, Operation, error)
	ListVolumeSnapshots(ctx context.Context, volumeID string) ([]Snapshot, error)
	GetSnapshot(ctx context.Context, snapshotID string) (Snapshot, error)
	DeleteSnapshot(ctx context.Context, snapshotID string) (Operation, error)

	GetServer(ctx context.Context, serverID string) (Server, error)
	GetOperation(ctx context.Context, operationID string) (Operation, error)
	// ListActiveOperations returns every pending or running operation of the account: one call answers for all the
	// operations the driver is waiting for (OperationWatcher).
	ListActiveOperations(ctx context.Context) ([]Operation, error)

	// GetStorageCapacity reads how much new storage of each tier the API takes next to the server: for local-nvme,
	// the room left in the Ankra Local pool of the server's compute node, by the rule CreateVolume is refused with.
	GetStorageCapacity(ctx context.Context, serverID string) (StorageCapacity, error)
}

// DeviceSerialFor is the virtio serial of a storage's disk: the first DeviceSerialLength characters of its id.
func DeviceSerialFor(storageID string) string {
	if len(storageID) <= DeviceSerialLength {
		return storageID
	}
	return storageID[:DeviceSerialLength]
}

// StatusCode is the HTTP status of an API error, 0 for any other error.
func StatusCode(callError error) int {
	var apiError *ankraapi.Error
	if errors.As(callError, &apiError) {
		return apiError.StatusCode
	}
	return 0
}

// IsNotFound reports whether the API answered 404.
func IsNotFound(callError error) bool {
	return StatusCode(callError) == http.StatusNotFound
}

// The reasons the API names, in the "reason" member of its problem document, when it refuses a request because the
// platform is short of something rather than because of anything the account did.
const (
	// ShortfallReasonCapacity is a zone without room for the request right now; the API answers it 503.
	ShortfallReasonCapacity = "capacity_unavailable"
	// ShortfallReasonNotOffered is something the zone does not take; the API answers it 409. A storage whose tier, or
	// whose node's Ankra Local pool, takes no new storage is refused with it.
	ShortfallReasonNotOffered = "not_available_in_zone"
)

// StorageShortfallDetail is the detail the API puts beside a shortfall reason when it refuses a new storage. It is
// prose for the customer and is reworded without notice, so nothing may match on it: the fakes carry it to answer as
// the API does, and IsStorageUnavailable reads the reason.
const StorageShortfallDetail = "The requested storage is not available in this zone right now. " +
	"Try another storage tier or another zone of the region, or try again later."

// storageBackendUnavailableDetail opened the API's detail for the same refusal before the API named a reason: an API
// of that age answers 409 with this text and no reason member.
const storageBackendUnavailableDetail = "the storage backend is not available in this zone"

// IsStorageUnavailable reports whether the API refused a new storage because its tier, or the node it must land on, has
// no room for it: another node, or a later attempt once room was made, can take it.
//
// The reason member of the problem document decides, with the status the API pairs it with. The detail does not: the
// driver once matched on the detail's wording, the API reworded it for customers a day later, and from then on a full
// Ankra Local pool was answered as a final failure, which external-provisioner retries on the same node for as long as
// the pod waits. Only the wording of an API that had no reason member yet is still recognised by its text.
func IsStorageUnavailable(callError error) bool {
	var apiError *ankraapi.Error
	if !errors.As(callError, &apiError) {
		return false
	}
	switch shortfallReason(apiError) {
	case ShortfallReasonCapacity:
		return apiError.StatusCode == http.StatusServiceUnavailable
	case ShortfallReasonNotOffered:
		return apiError.StatusCode == http.StatusConflict
	}
	return apiError.StatusCode == http.StatusConflict && strings.Contains(apiError.Detail, storageBackendUnavailableDetail)
}

// shortfallReason is the reason member of the problem document the API answered with, "" when the answer has none or
// is not a JSON object.
func shortfallReason(apiError *ankraapi.Error) string {
	var problem struct {
		Reason string `json:"reason"`
	}
	if decodeError := json.Unmarshal(apiError.Body, &problem); decodeError != nil {
		return ""
	}
	return problem.Reason
}

// NewError builds the error the API would return, for fakes and the thin HTTP calls.
func NewError(statusCode int, detail string) error {
	return &ankraapi.Error{StatusCode: statusCode, Title: http.StatusText(statusCode), Detail: detail}
}

// NewShortfallError builds the error the API returns for a platform shortfall: the problem document with its reason
// member, as the body the client keeps. For fakes.
func NewShortfallError(statusCode int, detail string, reason string) error {
	body, _ := json.Marshal(map[string]any{
		"type": "about:blank", "title": http.StatusText(statusCode), "status": statusCode, "detail": detail, "reason": reason,
	})
	return &ankraapi.Error{StatusCode: statusCode, Title: http.StatusText(statusCode), Detail: detail, Body: body}
}

// ErrOperationFailed is returned by OperationWatcher.Wait when the operation ends in failure or is cancelled.
var ErrOperationFailed = errors.New("operation did not succeed")
