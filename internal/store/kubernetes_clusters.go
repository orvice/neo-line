package store

import (
	"context"
	"errors"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Kubernetes cluster authentication types. Every cluster declares exactly one,
// and the three are mutually exclusive: a record that names two would leave the
// server guessing which credential to present, which is how one cluster ends up
// answering with another's identity.
const (
	// KubernetesAuthKubeconfig stores a complete kubeconfig document inline.
	KubernetesAuthKubeconfig = "kubeconfig"
	// KubernetesAuthAPIServerToken stores an API server URL plus a bearer token.
	KubernetesAuthAPIServerToken = "api_server_token"
	// KubernetesAuthAPIServerClientCert stores an API server URL plus a client
	// certificate/key pair (mTLS).
	KubernetesAuthAPIServerClientCert = "api_server_client_cert"
)

// Kubernetes cluster management errors.
//
// They are sentinels so the Connect layer can map each onto a precise code, and
// none of them interpolates a value: a conflict message that echoed a submitted
// credential would defeat the whole redaction boundary.
var (
	// ErrKubernetesClusterIDRequired reports a record with no id. The id is the
	// routing key every request names, so it is never generated silently.
	ErrKubernetesClusterIDRequired = errors.New("kubernetes cluster id is required")
	// ErrKubernetesClusterIDTaken reports a create whose id already exists.
	ErrKubernetesClusterIDTaken = errors.New("kubernetes cluster id already exists")
	// ErrKubernetesClusterNameRequired reports a record with no display name.
	ErrKubernetesClusterNameRequired = errors.New("kubernetes cluster name is required")
)

// KubernetesCluster is one console-managed cluster connection.
//
// The credential fields are persisted in MongoDB (ADR-0001 stores credentials in
// the database and relies on a redacted read surface rather than field-level
// encryption) and are tagged `json:"-"`: the only way credential material can
// leave this process is a caller that explicitly reads the field, never a struct
// dump, a JSON encoding or a log line built from the value.
//
// ServerHost is the redacted `scheme://host` display form. It is stored rather
// than derived at read time so a list response never has to touch a credential
// to answer.
type KubernetesCluster struct {
	ID   string `bson:"id" json:"id"`
	Name string `bson:"name" json:"name"`
	// AuthType is one of the KubernetesAuth* constants.
	AuthType string `bson:"auth_type" json:"auth_type"`
	// Enabled gates the connection. A disabled cluster keeps its credentials but
	// never builds a client, so it cannot answer a request.
	Enabled bool `bson:"enabled" json:"enabled"`
	// ServerHost is the redacted scheme://host shown to operators.
	ServerHost string `bson:"server_host,omitempty" json:"server_host,omitempty"`
	// KubeconfigContext selects a context inside Kubeconfig. Empty uses the
	// document's current-context.
	KubeconfigContext string `bson:"kubeconfig_context,omitempty" json:"kubeconfig_context,omitempty"`
	// InsecureSkipTLSVerify disables certificate verification for the
	// api_server_* auth types. It is mutually exclusive with CACert.
	InsecureSkipTLSVerify bool `bson:"insecure_skip_tls_verify,omitempty" json:"insecure_skip_tls_verify,omitempty"`
	// LastVerifiedAt is when a probe last succeeded. Nil means never verified.
	LastVerifiedAt *time.Time `bson:"last_verified_at,omitempty" json:"last_verified_at,omitempty"`
	CreatedAt      time.Time  `bson:"created_at" json:"created_at"`
	UpdatedAt      time.Time  `bson:"updated_at" json:"updated_at"`

	// Credential material. Never JSON-encoded, never returned by a read surface.
	Kubeconfig  string `bson:"kubeconfig,omitempty" json:"-"`
	CACert      string `bson:"ca_cert,omitempty" json:"-"`
	BearerToken string `bson:"bearer_token,omitempty" json:"-"`
	ClientCert  string `bson:"client_cert,omitempty" json:"-"`
	ClientKey   string `bson:"client_key,omitempty" json:"-"`
}

// CredentialConfigured reports whether the record carries credential material,
// without revealing which or how much. It is the only credential-derived value a
// read surface may show.
func (c KubernetesCluster) CredentialConfigured() bool {
	return strings.TrimSpace(c.Kubeconfig) != "" ||
		strings.TrimSpace(c.BearerToken) != "" ||
		(strings.TrimSpace(c.ClientCert) != "" && strings.TrimSpace(c.ClientKey) != "")
}

// KubernetesClusterStore is the cluster-connection persistence surface.
//
// Like IPRotationPolicyStore it is deliberately not part of Store: only the
// Kubernetes cluster manager touches these documents, and keeping them in a
// narrow interface means a caller can be handed exactly the capability it needs.
type KubernetesClusterStore interface {
	ListKubernetesClusters(ctx context.Context, limit int64, pageToken string) ([]KubernetesCluster, string, error)
	GetKubernetesCluster(ctx context.Context, id string) (KubernetesCluster, error)
	CreateKubernetesCluster(ctx context.Context, cluster KubernetesCluster) (KubernetesCluster, error)
	UpdateKubernetesCluster(ctx context.Context, id string, cluster KubernetesCluster) (KubernetesCluster, error)
	DeleteKubernetesCluster(ctx context.Context, id string) error
	TouchKubernetesClusterVerifiedAt(ctx context.Context, id string, verifiedAt time.Time) error
}

var _ KubernetesClusterStore = (*MongoStore)(nil)

// kubernetesClusterCollectionName is the MongoDB collection that holds cluster
// connections. It is a constant because an operator inspecting or migrating the
// data names it, so a rename is a migration, not a refactor.
const kubernetesClusterCollectionName = "kubernetes_clusters"

func (s *MongoStore) kubernetesClusters() *mongo.Collection {
	return s.database.Collection(kubernetesClusterCollectionName)
}

// EnsureKubernetesClusterIndexes creates the indexes for the
// kubernetes_clusters collection.
//
// The unique index on id is the storage-level guarantee behind "one cluster per
// id": without it two concurrent creates could both pass an application check and
// leave two credentials claiming the same routing key.
func (s *MongoStore) EnsureKubernetesClusterIndexes(ctx context.Context) error {
	if _, err := s.kubernetesClusters().Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "id", Value: 1}},
		Options: options.Index().SetUnique(true).SetName("uniq_id"),
	}); err != nil {
		return err
	}
	if _, err := s.kubernetesClusters().Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "created_at", Value: -1}},
		Options: options.Index().SetName("created_at_desc"),
	}); err != nil {
		return err
	}
	return nil
}

// ListKubernetesClusters returns one page of cluster connections, newest first.
func (s *MongoStore) ListKubernetesClusters(ctx context.Context, limit int64, pageToken string) ([]KubernetesCluster, string, error) {
	return findPage[KubernetesCluster](ctx, s.kubernetesClusters(), bson.M{}, limit, pageToken, bson.D{{Key: "created_at", Value: -1}})
}

// GetKubernetesCluster returns one cluster connection including its credentials.
// The caller is responsible for never rendering the credential fields.
func (s *MongoStore) GetKubernetesCluster(ctx context.Context, id string) (KubernetesCluster, error) {
	var cluster KubernetesCluster
	err := s.kubernetesClusters().FindOne(ctx, bson.M{"id": id}).Decode(&cluster)
	return cluster, err
}

// CreateKubernetesCluster inserts a new cluster connection.
//
// A duplicate id is reported as ErrKubernetesClusterIDTaken rather than the raw
// driver error, so the Connect layer can answer AlreadyExists without inspecting
// a driver type.
func (s *MongoStore) CreateKubernetesCluster(ctx context.Context, cluster KubernetesCluster) (KubernetesCluster, error) {
	cluster.ID = strings.TrimSpace(cluster.ID)
	cluster.Name = strings.TrimSpace(cluster.Name)
	if cluster.ID == "" {
		return KubernetesCluster{}, ErrKubernetesClusterIDRequired
	}
	if cluster.Name == "" {
		return KubernetesCluster{}, ErrKubernetesClusterNameRequired
	}
	now := time.Now().UTC()
	cluster.CreatedAt = now
	cluster.UpdatedAt = now
	if _, err := s.kubernetesClusters().InsertOne(ctx, cluster); err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return KubernetesCluster{}, ErrKubernetesClusterIDTaken
		}
		return KubernetesCluster{}, err
	}
	return cluster, nil
}

// UpdateKubernetesCluster replaces one cluster connection. The id and creation
// time are preserved from the stored document; everything else comes from the
// caller, which is what makes an empty credential field mean "clear it" at this
// layer. Deciding that an empty field means "keep the old credential" is the
// manager's job, not the store's.
func (s *MongoStore) UpdateKubernetesCluster(ctx context.Context, id string, cluster KubernetesCluster) (KubernetesCluster, error) {
	existing, err := s.GetKubernetesCluster(ctx, id)
	if err != nil {
		return KubernetesCluster{}, err
	}
	cluster.ID = id
	cluster.CreatedAt = existing.CreatedAt
	cluster.UpdatedAt = time.Now().UTC()
	if _, err := s.kubernetesClusters().ReplaceOne(ctx, bson.M{"id": id}, cluster); err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return KubernetesCluster{}, ErrKubernetesClusterIDTaken
		}
		return KubernetesCluster{}, err
	}
	return cluster, nil
}

// DeleteKubernetesCluster removes one cluster connection.
func (s *MongoStore) DeleteKubernetesCluster(ctx context.Context, id string) error {
	res, err := s.kubernetesClusters().DeleteOne(ctx, bson.M{"id": id})
	if err != nil {
		return err
	}
	if res.DeletedCount == 0 {
		return mongo.ErrNoDocuments
	}
	return nil
}

// TouchKubernetesClusterVerifiedAt records a successful connection probe.
//
// It updates two fields with one $set instead of replacing the document, so a
// concurrent credential rotation cannot be clobbered by a stale full-document
// write and the credentials are never read back into this process just to bump a
// timestamp.
func (s *MongoStore) TouchKubernetesClusterVerifiedAt(ctx context.Context, id string, verifiedAt time.Time) error {
	res, err := s.kubernetesClusters().UpdateOne(ctx, bson.M{"id": id}, bson.M{
		"$set": bson.M{
			"last_verified_at": verifiedAt.UTC(),
			"updated_at":       time.Now().UTC(),
		},
	})
	if err != nil {
		return err
	}
	if res.MatchedCount == 0 {
		return mongo.ErrNoDocuments
	}
	return nil
}

// KubernetesClusterStoreOf returns the cluster-connection store behind st,
// looking through the status-view invalidation wrapper.
//
// It exists for the same reason as IPRotationPolicyStoreOf: in production every
// handler is handed the wrapper, and a type assertion on the wrapper alone would
// report the whole surface as unconfigured. Callers that hold a plain Store use
// this instead of widening Store itself.
func KubernetesClusterStoreOf(st Store) (KubernetesClusterStore, bool) {
	if s, ok := st.(KubernetesClusterStore); ok {
		return s, true
	}
	if f, ok := st.(interface {
		KubernetesClusters() KubernetesClusterStore
	}); ok {
		if s := f.KubernetesClusters(); s != nil {
			return s, true
		}
	}
	return nil, false
}
