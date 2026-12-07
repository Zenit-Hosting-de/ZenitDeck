// Package accounts implements the central management of Linux users and SSH
// keys on managed servers (Phase 1 step 8): the SSH key library, assignments
// of keys to unix users on servers and logical clusters, the resolution of
// effective keys, the sync job that pushes them to the servers, the expiry
// sweep and the "ssh_keys" drift kind.
//
// # Effective keys
//
// The effective keys of (server, unix user) are the union of
//
//   - library keys assigned to the server,
//   - library keys assigned to every logical cluster the server is a member of,
//   - inline keys stored for exactly this server and user
//     (AccountService.SetAuthorizedKeys),
//
// deduplicated by SHA256 fingerprint, without expired keys (Resolve). They
// form the complete content of the ZenitDeck-managed block in the user's
// authorized_keys; the agent never touches entries outside that block.
//
// # Keys
//
// ParsePublicKey accepts exactly one authorized_keys line without options,
// with an allowed key type (Config.AllowedKeyTypes) and, for RSA, at least
// Config.MinRSABits. Only public keys are stored (ssh_keys.public_key is
// "type base64"); lines containing "PRIVATE KEY" are rejected with a
// dedicated error.
//
// # Sync
//
// Syncer is the handler of the job kind "accounts.ssh_keys.sync" (KindSync).
// For each server of the target (the server or the members of the cluster)
// it pushes the effective keys of every managed user (users with assignments,
// inline keys or a previous push, ssh_key_sync_state) with the agent action
// SetManagedKeys. Offline servers are skipped and reported per server; the
// "ssh_keys" drift kind detects them later. Library.Assign/Unassign/UpdateKey/
// DeleteKey enqueue sync jobs in the same transaction as the change and its
// audit entry (Config.AutoSync, opt-out per request).
//
// Sweeper runs periodically (Config.ExpirySweepInterval) and enqueues syncs
// for the targets of keys that expired since the last sweep.
//
// # Agent protocol
//
// The package talks to the agent's users module only through the Protocol
// interface (typed actions of zenitdeck.agent.v1). Its implementation maps
// the operations to the agent proto messages of the users module (owned by
// the agent side of step 8) and is wired by the panel server; everything else
// (validation, resolution, sync, drift) is independent of those messages.
//
// # Drift
//
// DriftKind ("ssh_keys", spec {"unix_user": "deploy"}) compares the managed
// block of a user with the effective keys of the observed server and
// reconciles with SetManagedKeys. Register it with RegisterDriftKind on the
// registry of the drift checker.
package accounts
