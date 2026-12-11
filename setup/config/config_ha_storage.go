package config

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

// VerifyHAStorage rejects storage that cannot be recovered by a fresh candidate.
func (c *Zendrite) VerifyHAStorage(errs *ConfigErrors) {
	if !c.Global.HA.Enabled {
		return
	}
	// A single database also supplies the migration serialization and compatibility record.
	if c.Global.DatabaseOptions.ConnectionString == "" || c.Global.DatabaseOptions.ConnectionString.IsSQLite() {
		errs.Add("HA requires a global PostgreSQL database")
	} else if _, err := pgx.ParseConfig(string(c.Global.DatabaseOptions.ConnectionString)); err != nil {
		errs.Add("HA global PostgreSQL connection string is invalid")
	}
	for _, db := range c.haDatabases() {
		if db != "" && db != c.Global.DatabaseOptions.ConnectionString {
			errs.Add("HA requires all component databases to use the global PostgreSQL target")
			break
		}
	}
	js := c.Global.JetStream
	for _, address := range js.Addresses {
		if strings.TrimSpace(address) == "" {
			errs.Add("HA requires nonempty external JetStream addresses")
		}
	}
	if len(js.Addresses) == 0 || js.InMemory {
		errs.Add("HA requires external JetStream with persistent storage")
	}
	if js.Replicas != 3 && js.Replicas != 5 {
		errs.Add("HA requires global.jetstream.replicas to be 3 or 5")
	}
	if js.TopicPrefix == "" {
		errs.Add("HA requires a nonempty JetStream topic_prefix")
	}
	if c.MediaAPI.StorageType() != "s3" && (c.MediaAPI.StorageType() != "local" || !c.MediaAPI.Storage.Local.Shared) {
		errs.Add("HA requires S3 media or media_api.storage.local.shared with a shared POSIX filesystem")
	}
	if c.SyncAPI.Fulltext.Enabled && !c.SyncAPI.Fulltext.RebuildOnStartup {
		errs.Add("HA search requires sync_api.search.rebuild_on_startup")
	}
	for _, msc := range c.MSCs.normalized() {
		if _, ok := haQualifiedMSCs[msc]; !ok {
			errs.Add(fmt.Sprintf("HA does not support the experimental MSC %q; only %s are qualified for HA", msc, strings.Join(sortedKeys(haQualifiedMSCs), ", ")))
		}
	}
}

// haQualifiedMSCs are the experimental MSCs whose storage, request handling
// and takeover behavior passed HA qualification. Every other MSC is refused.
var haQualifiedMSCs = map[string]struct{}{
	// The retention policy configuration endpoint. It has no state of its
	// own: each request reports global.retention.
	"msc1763": {},
	// Peeking over federation.
	"msc2444": {},
	// Peeking via /sync.
	"msc2753": {},
	// Threading; its relationship index lives in mscs.database.
	"msc2836": {},
	// Removing account data. It has no state of its own: entries are
	// deleted from the user API database.
	"msc3391": {},
	// Push rules for related events. It has no state of its own: the reply
	// rule is added to the stored rules when they are read, and related events
	// are read from the roomserver.
	"msc3664": {},
	// Specific errcodes for refused sends and membership changes. It has no
	// state of its own: each refusal reads the roomserver's current state.
	"msc3848": {},
	// Delegated OIDC authentication. Its accounts, devices, external ID
	// mappings and login tokens live in the user API database. What it holds
	// in process memory (introspection and discovery caches, legacy SSO
	// sessions and the provider-issued tokens behind their login tokens,
	// cross-signing reset confirmations) is lost on takeover, and every one
	// of them fails closed: the client retries or starts the flow again.
	"msc3861": {},
	// Key claims and queries answered by application services. They keep
	// no state of their own: each request asks the application service.
	"msc3983": {},
	"msc3984": {},
	// Redacting a user's events in a room. It has no state of its own: each
	// redaction is a roomserver write to the global database, the request
	// finds what is left to redact afresh, and redacted events are skipped,
	// so a client retrying against the successor carries on where the
	// former owner stopped.
	"msc4194": {},
	// Limiting key queries to users who share a room. It has no state of its
	// own: each request reads the roomserver memberships.
	"msc4263": {},
	// Redacting a user's events with a kick or ban. It has no state of its
	// own: the redactions are roomserver writes to the global database,
	// made by the candidate that processes the kick or ban.
	"msc4293": {},
	// The current forward extremities of a room over federation. It has no
	// state of its own: each request reads the roomserver's latest events.
	"msc4370": {},
	// Targeted room member queries. It has no state of its own: each
	// request reads the roomserver memberships.
	"msc4502": {},
	// Application services serving a part of the APIs. It keeps no state of
	// its own: each request is forwarded to the application service or, for
	// fed_proxy, sent over federation. Its per-origin rate limits live in
	// process memory, like every other rate limit.
	"msc4512": {},
}

func sortedKeys(m map[string]struct{}) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// normalized returns the enabled MSCs sorted and without duplicates. Names are
// kept verbatim, because Enabled matches them exactly: an "MSC2836" entry
// enables nothing and is refused by HA as unknown.
func (c *MSCs) normalized() []string {
	mscs := slices.Clone(c.MSCs)
	sort.Strings(mscs)
	return slices.Compact(mscs)
}

func (c *Zendrite) haDatabases() []DataSource {
	databases := []DataSource{c.RoomServer.Database.ConnectionString, c.SyncAPI.Database.ConnectionString, c.MediaAPI.Database.ConnectionString, c.FederationAPI.Database.ConnectionString, c.KeyServer.Database.ConnectionString, c.UserAPI.AccountDatabase.ConnectionString, c.RelayAPI.Database.ConnectionString}
	// mscs.database is only opened for MSC2836, and a generated configuration
	// sets it whether or not the MSC is enabled.
	if c.MSCs.Enabled("msc2836") {
		databases = append(databases, c.MSCs.Database.ConnectionString)
	}
	return databases
}

// haIdentityFormat distinguishes this fingerprint from the one recorded by
// builds that also hashed their executable, so the two can never compare
// equal and such a deployment is refused rather than joined.
const haIdentityFormat = "deployment-identity/v1"

// HACompatibility fingerprints the deployment's identity: shared signing
// identities, storage targets, namespaces and the features that change what
// candidates store. It deliberately excludes the executable, whose
// compatibility the build's HA upgrade contract declares instead, so that a
// rolling upgrade can change the build but never the deployment.
// Credentials and private signing material are never included in the record.
func (c *Zendrite) HACompatibility() (string, error) {
	db, err := pgx.ParseConfig(string(c.Global.DatabaseOptions.ConnectionString))
	if err != nil {
		return "", fmt.Errorf("invalid HA PostgreSQL target")
	}
	identities := make([]string, 0)
	for _, id := range c.Global.SigningIdentities() {
		if len(id.PrivateKey) != ed25519.PrivateKeySize {
			return "", fmt.Errorf("invalid HA signing identity")
		}
		identities = append(identities, string(id.ServerName)+":"+string(id.KeyID)+":"+hex.EncodeToString(id.PrivateKey[ed25519.SeedSize:]))
	}
	sort.Strings(identities)
	addresses := make([]string, 0, len(c.Global.JetStream.Addresses))
	for _, address := range c.Global.JetStream.Addresses {
		u, parseErr := url.Parse(address)
		if parseErr != nil {
			return "", fmt.Errorf("invalid HA NATS address")
		}
		u.User = nil
		addresses = append(addresses, u.String())
	}
	sort.Strings(addresses)
	targets := []string{fmt.Sprintf("%s:%d", db.Host, db.Port)}
	for _, fallback := range db.Fallbacks {
		targets = append(targets, fmt.Sprintf("%s:%d", fallback.Host, fallback.Port))
	}
	s3 := c.MediaAPI.Storage.S3
	// Runtime parameters include search_path; only their digest enters the final digest.
	// Candidates must agree on the enabled MSCs: they change the routes served,
	// the JetStream consumers and the tables written. Their storage is the
	// global database, which VerifyHAStorage enforces and targets covers.
	fields := []any{haIdentityFormat, identities, targets, db.User, db.Database, db.RuntimeParams, addresses, c.Global.JetStream.TopicPrefix, c.Global.JetStream.JetStreamDomain, c.Global.JetStream.Replicas, c.MediaAPI.StorageType(), c.MediaAPI.Storage.Local, c.MediaAPI.BasePath, s3.Endpoint, s3.Region, s3.Bucket, s3.Prefix, c.SyncAPI.Fulltext.Enabled, c.SyncAPI.Fulltext.Language, c.MSCs.normalized()}
	// Appended only when enabled, so that deployments without it keep the
	// identity they already recorded.
	if c.MSCs.Enabled("msc3861") {
		fields = append(fields, c.MSCs.MSC3861.haIdentity())
	}
	data, err := json.Marshal(fields)
	if err != nil {
		return "", fmt.Errorf("encode HA compatibility: %w", err)
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:]), nil
}

// msc3861HAIdentity is the part of the MSC3861 configuration that candidates
// must agree on. The issuer keys every stored external ID mapping, the client
// is who this deployment is to the provider, and whether the MAS provisioning
// API is enabled decides how a new subject's localpart is chosen and whether
// the provider can call back at all. Secrets are never included: rotating the
// client secret or the admin token is not a change of identity.
type msc3861HAIdentity struct {
	Issuer          string `json:"issuer"`
	ClientID        string `json:"client_id"`
	MASProvisioning bool   `json:"mas_provisioning"`
}

func (c *MSC3861Config) haIdentity() msc3861HAIdentity {
	return msc3861HAIdentity{
		// Mappings are stored under the issuer without its trailing slash.
		Issuer:          strings.TrimSuffix(c.Issuer, "/"),
		ClientID:        c.ClientID,
		MASProvisioning: c.AdminToken != "",
	}
}
