package cosi

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cosiapi "sigs.k8s.io/container-object-storage-interface/proto"

	"github.com/ankraio/ankra-cloud-csi/internal/cloud"
)

// Keys of the S3 credential set the provisioner sidecar writes into a BucketAccess's Secret.
const (
	credentialsS3              = "s3"
	credentialsAccessKeyID     = "accessKeyID"
	credentialsAccessSecretKey = "accessSecretKey"
	credentialsEndpoint        = "endpoint"
	credentialsRegion          = "region"
)

const (
	bucketLockPrefix             = "bucket/"
	bucketClassParametersAllowed = ParameterZone + ", " + ParameterBucketNamePrefix
)

// bucketParameters are a BucketClass's parameters.
type bucketParameters struct {
	zone        string
	classPrefix string
}

func parseBucketParameters(parameters map[string]string) (bucketParameters, error) {
	var parsed bucketParameters
	var unknown []string
	for key, value := range parameters {
		switch key {
		case ParameterZone:
			parsed.zone = strings.TrimSpace(value)
		case ParameterBucketNamePrefix:
			parsed.classPrefix = value
		default:
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return bucketParameters{}, fmt.Errorf("unknown BucketClass parameters %s; %s takes %s",
			strings.Join(unknown, ", "), Name, bucketClassParametersAllowed)
	}
	if parsed.zone == "" {
		return bucketParameters{}, fmt.Errorf("the BucketClass parameter %s is required", ParameterZone)
	}
	if strings.Contains(parsed.zone, "/") {
		return bucketParameters{}, fmt.Errorf("zone %q is not a zone name", parsed.zone)
	}
	if parsed.classPrefix != "" {
		if prefixError := ValidateClassPrefix(parsed.classPrefix); prefixError != nil {
			return bucketParameters{}, prefixError
		}
	}
	return parsed, nil
}

// DriverCreateBucket enables object storage in the class's zone (idempotent), derives the bucket name from the COSI
// bucket name and creates the bucket with S3. A bucket this account already owns is success, so a retry finds the
// bucket it created. The bucket id is `<zone>/<bucket name>`.
func (driver *Driver) DriverCreateBucket(ctx context.Context, request *cosiapi.DriverCreateBucketRequest) (*cosiapi.DriverCreateBucketResponse, error) {
	cosiName := request.GetName()
	if cosiName == "" {
		return nil, status.Error(codes.InvalidArgument, "the bucket name is required")
	}
	parameters, parameterError := parseBucketParameters(request.GetParameters())
	if parameterError != nil {
		return nil, status.Error(codes.InvalidArgument, parameterError.Error())
	}
	release, isLocked := driver.lock(bucketLockPrefix + cosiName)
	if !isLocked {
		return nil, status.Errorf(codes.Aborted, "bucket %s is already being created or deleted", cosiName)
	}
	defer release()

	storage, key, enableError := driver.options.API.EnableObjectStorage(ctx, parameters.zone)
	if enableError != nil {
		return nil, apiStatus(enableError, "enable object storage in zone %s", parameters.zone)
	}
	bucketName, nameError := BucketName(storage.BucketPrefix, parameters.classPrefix, cosiName)
	if nameError != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "zone %s: %v", parameters.zone, nameError)
	}
	buckets, connectError := driver.options.Buckets(storage, key)
	if connectError != nil {
		return nil, status.Errorf(codes.Internal, "connect to the S3 endpoint of zone %s: %v", parameters.zone, connectError)
	}
	createError := buckets.CreateBucket(ctx, bucketName)
	switch {
	case createError == nil, errors.Is(createError, ErrBucketAlreadyOwned):
	case errors.Is(createError, ErrBucketAlreadyExists):
		// Some S3 servers answer BucketAlreadyExists to the bucket's own owner too: a bucket the key can open is ours.
		if headError := buckets.HeadBucket(ctx, bucketName); headError != nil {
			return nil, status.Errorf(codes.FailedPrecondition,
				"the bucket name %s in zone %s belongs to someone else; set another %s on the BucketClass: %v",
				bucketName, parameters.zone, ParameterBucketNamePrefix, headError)
		}
	default:
		return nil, s3Status(createError, "create bucket %s in zone %s", bucketName, parameters.zone)
	}
	driver.logger.Info("bucket ready", "bucket", bucketName, "zone", parameters.zone, "cosi_name", cosiName)
	return &cosiapi.DriverCreateBucketResponse{
		BucketId: BucketID(parameters.zone, bucketName),
		BucketInfo: &cosiapi.Protocol{Type: &cosiapi.Protocol_S3{S3: &cosiapi.S3{
			Region: Region, SignatureVersion: cosiapi.S3SignatureVersion_S3V4}}},
	}, nil
}

// DriverDeleteBucket deletes the bucket with S3. It never deletes objects: a bucket that still holds any is refused
// with FAILED_PRECONDITION until it is emptied. A bucket that does not exist, or a zone where object storage was
// never enabled, is success.
func (driver *Driver) DriverDeleteBucket(ctx context.Context, request *cosiapi.DriverDeleteBucketRequest) (*cosiapi.DriverDeleteBucketResponse, error) {
	zone, bucketName, parseError := ParseBucketID(request.GetBucketId())
	if parseError != nil {
		return nil, status.Error(codes.InvalidArgument, parseError.Error())
	}
	release, isLocked := driver.lock(bucketLockPrefix + request.GetBucketId())
	if !isLocked {
		return nil, status.Errorf(codes.Aborted, "bucket %s is already being deleted", request.GetBucketId())
	}
	defer release()

	buckets, connectError := driver.connect(ctx, zone)
	if connectError != nil {
		if cloud.IsNotFound(connectError) {
			return &cosiapi.DriverDeleteBucketResponse{}, nil
		}
		return nil, apiStatus(connectError, "read the object storage of zone %s", zone)
	}
	deleteError := buckets.DeleteBucket(ctx, bucketName)
	switch {
	case deleteError == nil, errors.Is(deleteError, ErrBucketNotFound):
		driver.logger.Info("bucket deleted", "bucket", bucketName, "zone", zone)
		return &cosiapi.DriverDeleteBucketResponse{}, nil
	case errors.Is(deleteError, ErrBucketNotEmpty):
		return nil, status.Errorf(codes.FailedPrecondition,
			"bucket %s in zone %s still holds objects; %s never deletes objects: empty the bucket and the deletion is retried",
			bucketName, zone, Name)
	}
	return nil, s3Status(deleteError, "delete bucket %s in zone %s", bucketName, zone)
}

// DriverGrantBucketAccess makes an S3 key that opens the access's bucket and nothing else, and answers it as the S3
// credentials of the access, with the key's name as the account id. The key is named after the access and this
// installation (keyName), so a retry, also one after a grant that timed out, answers the key the first attempt made.
// While a grant or revoke of the same key runs, a second one is ABORTED, and a key this driver revoked is not made
// again (FAILED_PRECONDITION). Only the Key authentication type is supported. A zone whose object storage cannot hold
// a key to one bucket is refused with FAILED_PRECONDITION; the account's own key is never handed out.
func (driver *Driver) DriverGrantBucketAccess(ctx context.Context, request *cosiapi.DriverGrantBucketAccessRequest) (*cosiapi.DriverGrantBucketAccessResponse, error) {
	switch request.GetAuthenticationType() {
	case cosiapi.AuthenticationType_Key:
	case cosiapi.AuthenticationType_IAM:
		return nil, status.Errorf(codes.Unimplemented,
			"%s supports authenticationType Key only: Ankra Cloud object storage has no IAM or workload identity", Name)
	default:
		return nil, status.Errorf(codes.InvalidArgument, "authentication type %s is not supported; use Key",
			request.GetAuthenticationType())
	}
	accountName := request.GetName()
	if accountName == "" {
		return nil, status.Error(codes.InvalidArgument, "the access name is required")
	}
	zone, bucketName, parseError := ParseBucketID(request.GetBucketId())
	if parseError != nil {
		return nil, status.Error(codes.InvalidArgument, parseError.Error())
	}
	keyName := driver.keyName(accountName)
	release, isLocked := driver.lock(accessLockPrefix + zone + "/" + keyName)
	if !isLocked {
		return nil, status.Errorf(codes.Aborted, "the key %s in zone %s is already being granted or revoked", keyName, zone)
	}
	defer release()
	if driver.revoked.wasRevoked(zone+"/"+keyName, driver.options.Now()) {
		return nil, status.Errorf(codes.FailedPrecondition,
			"the key %s in zone %s was revoked: its BucketAccess is being deleted", keyName, zone)
	}
	storage, getError := driver.options.API.GetObjectStorage(ctx, zone)
	if getError != nil {
		return nil, apiStatus(getError, "read the object storage of zone %s", zone)
	}
	key, createError := driver.options.API.CreateObjectStorageBucketKey(ctx, zone, bucketName, keyName)
	if createError != nil {
		return nil, apiStatus(createError, "create a key to bucket %s in zone %s", bucketName, zone)
	}
	return &cosiapi.DriverGrantBucketAccessResponse{
		AccountId: keyName,
		Credentials: map[string]*cosiapi.CredentialDetails{
			credentialsS3: {Secrets: map[string]string{
				credentialsAccessKeyID:     key.AccessKeyID,
				credentialsAccessSecretKey: key.SecretAccessKey,
				credentialsEndpoint:        storage.Endpoint,
				credentialsRegion:          Region,
			}},
		},
	}, nil
}

// DriverRevokeBucketAccess makes the access's key stop working; the account id is the key's name. A key that is gone is
// success: a retry finds it revoked already, and an access granted before version 0.2.0 of the driver never had a key
// of its own. A key whose grant is still running is ABORTED, and the sidecar retries the revoke once the grant is done.
// A tagged key's untagged twin `ba-<uid>` goes too: a grant that failed under a driver that did not tag its keys and
// was retried by one that does may have left it.
//
// The sidecar sends an empty account id when the access was deleted after the sidecar put its finalizer on it but
// before it recorded the account id (see revokeUnnamed).
func (driver *Driver) DriverRevokeBucketAccess(ctx context.Context, request *cosiapi.DriverRevokeBucketAccessRequest) (*cosiapi.DriverRevokeBucketAccessResponse, error) {
	zone, bucketName, parseError := ParseBucketID(request.GetBucketId())
	if parseError != nil {
		return nil, status.Error(codes.InvalidArgument, parseError.Error())
	}
	keyName := request.GetAccountId()
	if keyName == "" {
		return driver.revokeUnnamed(ctx, zone, bucketName)
	}
	keyNames := []string{keyName}
	if uid, tag, isAccessKey := parseKeyName(keyName); isAccessKey && tag != "" {
		keyNames = append(keyNames, accountNamePrefix+uid)
	}
	for _, name := range keyNames {
		revokeError := driver.revokeKey(ctx, zone, name)
		if errors.Is(revokeError, errKeyBusy) {
			return nil, status.Errorf(codes.Aborted, "the key %s in zone %s is being granted or revoked", name, zone)
		}
		if revokeError != nil {
			return nil, apiStatus(revokeError, "revoke the key %s to bucket %s in zone %s", name, bucketName, zone)
		}
	}
	return &cosiapi.DriverRevokeBucketAccessResponse{}, nil
}

// revokeUnnamed answers a revoke without an account id. The key the access got, if its grant made one, is one of the
// bucket's keys: every key to the bucket whose BucketAccess is being deleted, or that this installation made for a
// BucketAccess that is gone, is revoked (see reap), and then the access may go. A driver that cannot list
// BucketAccesses cannot tell which key was the access's; it lets the access go and logs that a key may be left.
func (driver *Driver) revokeUnnamed(ctx context.Context, zone string, bucketName string) (*cosiapi.DriverRevokeBucketAccessResponse, error) {
	if driver.options.BucketAccesses == nil {
		driver.logger.Warn("a revoke named no key and the driver cannot list BucketAccesses: a key its grant made stays until revoked by hand",
			"bucket", bucketName, "zone", zone)
		return &cosiapi.DriverRevokeBucketAccessResponse{}, nil
	}
	keys, listError := driver.options.API.ListObjectStorageBucketKeys(ctx, zone)
	if listError != nil {
		if cloud.IsNotFound(listError) {
			return &cosiapi.DriverRevokeBucketAccessResponse{}, nil
		}
		return nil, apiStatus(listError, "list the bucket keys of zone %s", zone)
	}
	bucketKeys := make([]cloud.ObjectStorageBucketKey, 0, len(keys))
	for _, key := range keys {
		if key.Bucket == bucketName {
			bucketKeys = append(bucketKeys, key)
		}
	}
	_, isBusy, reapError := driver.reap(ctx, bucketKeys)
	if reapError != nil {
		return nil, apiStatus(reapError, "revoke the keys to bucket %s in zone %s that no BucketAccess needs", bucketName, zone)
	}
	if isBusy {
		return nil, status.Errorf(codes.Aborted, "a key to bucket %s in zone %s is being granted or revoked", bucketName, zone)
	}
	return &cosiapi.DriverRevokeBucketAccessResponse{}, nil
}

// connect reads the zone's object storage and key and connects to its S3 endpoint. A zone where the account never
// enabled object storage answers the API's 404.
func (driver *Driver) connect(ctx context.Context, zone string) (Buckets, error) {
	storage, getError := driver.options.API.GetObjectStorage(ctx, zone)
	if getError != nil {
		return nil, getError
	}
	key, keyError := driver.options.API.GetObjectStorageKey(ctx, zone)
	if keyError != nil {
		return nil, keyError
	}
	buckets, connectError := driver.options.Buckets(storage, key)
	if connectError != nil {
		return nil, status.Errorf(codes.Internal, "connect to the S3 endpoint of zone %s: %v", zone, connectError)
	}
	return buckets, nil
}
