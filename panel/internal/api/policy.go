// Package api implements the Connect handlers of the panel API used by the
// frontend and (later) the CLI.
package api

import (
	"maps"

	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/accountsapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/apitokensapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/backupsapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clusterapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clusterpluginsapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/containersapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/firewallapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gameserversapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/helmapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8sapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8smonitorapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8snodesapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8sresourcesapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/playbooksapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/provisioningapi"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// Services returns the descriptors of every API service the panel serves.
// Policy covers exactly their procedures (a test asserts it); the server
// mounts a handler for each of them.
func Services() []protoreflect.ServiceDescriptor {
	return []protoreflect.ServiceDescriptor{
		apiv1.File_zenitdeck_api_v1_auth_proto.Services().ByName("AuthService"),
		apiv1.File_zenitdeck_api_v1_server_proto.Services().ByName("ServerService"),
		apiv1.File_zenitdeck_api_v1_metrics_proto.Services().ByName("MetricsService"),
		apiv1.File_zenitdeck_api_v1_services_proto.Services().ByName("ServiceUnitService"),
		apiv1.File_zenitdeck_api_v1_updates_proto.Services().ByName("UpdateService"),
		apiv1.File_zenitdeck_api_v1_clusters_proto.Services().ByName("LogicalClusterService"),
		apiv1.File_zenitdeck_api_v1_clusters_proto.Services().ByName("RolloutService"),
		apiv1.File_zenitdeck_api_v1_clusters_proto.Services().ByName("MaintenanceService"),
		apiv1.File_zenitdeck_api_v1_alerts_proto.Services().ByName("AlertService"),
		apiv1.File_zenitdeck_api_v1_terminal_proto.Services().ByName("TerminalService"),
		apiv1.File_zenitdeck_api_v1_accounts_proto.Services().ByName("AccountService"),
		apiv1.File_zenitdeck_api_v1_accounts_proto.Services().ByName("SSHKeyLibraryService"),
		apiv1.File_zenitdeck_api_v1_firewall_proto.Services().ByName("FirewallService"),
		apiv1.File_zenitdeck_api_v1_kubernetes_proto.Services().ByName("KubernetesService"),
		apiv1.File_zenitdeck_api_v1_provisioning_proto.Services().ByName("ProvisioningService"),
		apiv1.File_zenitdeck_api_v1_helm_proto.Services().ByName("HelmService"),
		apiv1.File_zenitdeck_api_v1_k8sresources_proto.Services().ByName("K8sResourceService"),
		apiv1.File_zenitdeck_api_v1_k8snodes_proto.Services().ByName("K8sNodeService"),
		apiv1.File_zenitdeck_api_v1_k8smonitoring_proto.Services().ByName("K8sMonitoringService"),
		apiv1.File_zenitdeck_api_v1_containers_proto.Services().ByName("ContainerService"),
		apiv1.File_zenitdeck_api_v1_containers_proto.Services().ByName("ComposeService"),
		apiv1.File_zenitdeck_api_v1_tokens_proto.Services().ByName("APITokenService"),
		apiv1.File_zenitdeck_api_v1_playbooks_proto.Services().ByName("PlaybookService"),
		apiv1.File_zenitdeck_api_v1_gameservers_proto.Services().ByName("GameserverService"),
		apiv1.File_zenitdeck_api_v1_backups_proto.Services().ByName("BackupService"),
		apiv1.File_zenitdeck_api_v1_backups_proto.Services().ByName("VeleroService"),
		apiv1.File_zenitdeck_api_v1_clusterplugins_proto.Services().ByName("ClusterPluginService"),
	}
}

// Policy returns the access policy for every API procedure. The auth interceptor
// denies procedures that are missing here (default deny); a test asserts that
// every procedure of the served services (Services) has an entry.
//
// Some handlers check more than the minimum role: InstallUpdates with a reboot
// policy and RebootServer need admin plus a fresh second factor, CancelJob
// needs admin plus a fresh second factor (and a dangerous API token) for
// privileged, destructive, or unknown job kinds, SetAuthorizedKeys and
// SSHKeyLibraryService mutations need admin plus a fresh second factor (and a
// dangerous API token), the terminal handlers enforce the configurable
// terminal.min_role and a fresh second factor, DeleteCluster and reboot
// rollouts need a fresh second factor.
func Policy() map[string]auth.Access {
	m := map[string]auth.Access{
		// AuthService
		apiv1connect.AuthServiceLoginProcedure:      {Public: true},
		apiv1connect.AuthServiceVerifyTotpProcedure: {AllowPending: true, MinRole: auth.RoleReadonly},
		apiv1connect.AuthServiceLogoutProcedure:     {AllowPending: true, MinRole: auth.RoleReadonly},
		apiv1connect.AuthServiceMeProcedure:         {MinRole: auth.RoleReadonly},

		// ServerService
		apiv1connect.ServerServiceCreateEnrollTokenProcedure:       {MinRole: auth.RoleOperator},
		apiv1connect.ServerServiceListEnrollTokensProcedure:        {MinRole: auth.RoleOperator},
		apiv1connect.ServerServiceRevokeEnrollTokenProcedure:       {MinRole: auth.RoleAdmin},
		apiv1connect.ServerServiceListServersProcedure:             {MinRole: auth.RoleReadonly},
		apiv1connect.ServerServiceGetServerProcedure:               {MinRole: auth.RoleReadonly},
		apiv1connect.ServerServiceUpdateServerLabelsProcedure:      {MinRole: auth.RoleOperator},
		apiv1connect.ServerServiceDeleteServerProcedure:            {MinRole: auth.RoleAdmin},
		apiv1connect.ServerServicePingServerProcedure:              {MinRole: auth.RoleOperator},
		apiv1connect.ServerServiceRevokeAgentCertificatesProcedure: {MinRole: auth.RoleAdmin},
		apiv1connect.ServerServiceListServerEventsProcedure:        {MinRole: auth.RoleReadonly},

		// MetricsService (read only)
		apiv1connect.MetricsServiceGetLatestProcedure:   {MinRole: auth.RoleReadonly},
		apiv1connect.MetricsServiceQueryRangeProcedure:  {MinRole: auth.RoleReadonly},
		apiv1connect.MetricsServiceWatchLatestProcedure: {MinRole: auth.RoleReadonly},

		// ServiceUnitService
		apiv1connect.ServiceUnitServiceListUnitsProcedure:     {MinRole: auth.RoleReadonly},
		apiv1connect.ServiceUnitServiceGetUnitProcedure:       {MinRole: auth.RoleReadonly},
		apiv1connect.ServiceUnitServiceControlUnitProcedure:   {MinRole: auth.RoleOperator},
		apiv1connect.ServiceUnitServiceQueryJournalProcedure:  {MinRole: auth.RoleReadonly},
		apiv1connect.ServiceUnitServiceFollowJournalProcedure: {MinRole: auth.RoleReadonly},

		// UpdateService
		apiv1connect.UpdateServiceListUpdatesProcedure:    {MinRole: auth.RoleReadonly},
		apiv1connect.UpdateServiceRefreshUpdatesProcedure: {MinRole: auth.RoleOperator},
		apiv1connect.UpdateServiceInstallUpdatesProcedure: {MinRole: auth.RoleOperator},
		apiv1connect.UpdateServiceRebootServerProcedure:   {MinRole: auth.RoleAdmin},
		apiv1connect.UpdateServiceListJobsProcedure:       {MinRole: auth.RoleReadonly},
		apiv1connect.UpdateServiceGetJobProcedure:         {MinRole: auth.RoleReadonly},
		// Canceling privileged, destructive, or unknown job kinds also requires
		// admin + a fresh second factor (and a dangerous API token); checked by
		// UpdateService.CancelJob.
		apiv1connect.UpdateServiceCancelJobProcedure:      {MinRole: auth.RoleOperator},
		apiv1connect.UpdateServiceWatchJobProcedure:       {MinRole: auth.RoleReadonly},
		// Agent self-update; a downgrade also needs a fresh second factor
		// (checked by the handler).
		apiv1connect.UpdateServiceUpdateAgentsProcedure: {MinRole: auth.RoleOperator},

		// AlertService
		apiv1connect.AlertServiceListRulesProcedure:        {MinRole: auth.RoleReadonly},
		apiv1connect.AlertServiceGetRuleProcedure:          {MinRole: auth.RoleReadonly},
		apiv1connect.AlertServiceListChannelsProcedure:     {MinRole: auth.RoleReadonly},
		apiv1connect.AlertServiceListAlertsProcedure:       {MinRole: auth.RoleReadonly},
		apiv1connect.AlertServiceListSilencesProcedure:     {MinRole: auth.RoleReadonly},
		apiv1connect.AlertServiceWatchAlertsProcedure:      {MinRole: auth.RoleReadonly},
		apiv1connect.AlertServiceAcknowledgeAlertProcedure: {MinRole: auth.RoleOperator},
		apiv1connect.AlertServiceSilenceAlertsProcedure:    {MinRole: auth.RoleOperator},
		apiv1connect.AlertServiceDeleteSilenceProcedure:    {MinRole: auth.RoleOperator},
		apiv1connect.AlertServiceTestChannelProcedure:      {MinRole: auth.RoleOperator},
		apiv1connect.AlertServiceCreateRuleProcedure:       {MinRole: auth.RoleAdmin},
		apiv1connect.AlertServiceUpdateRuleProcedure:       {MinRole: auth.RoleAdmin},
		apiv1connect.AlertServiceDeleteRuleProcedure:       {MinRole: auth.RoleAdmin},
		apiv1connect.AlertServiceCreateChannelProcedure:    {MinRole: auth.RoleAdmin},
		apiv1connect.AlertServiceUpdateChannelProcedure:    {MinRole: auth.RoleAdmin},
		apiv1connect.AlertServiceDeleteChannelProcedure:    {MinRole: auth.RoleAdmin},

		// TerminalService (the handler re-checks terminal.min_role, default
		// admin, and the fresh second factor; recordings are admin only).
		apiv1connect.TerminalServiceCreateTerminalTicketProcedure: {MinRole: auth.RoleOperator},
		apiv1connect.TerminalServiceListSessionsProcedure:         {MinRole: auth.RoleOperator},
		apiv1connect.TerminalServiceGetRecordingProcedure:         {MinRole: auth.RoleAdmin},
	}
	// LogicalClusterService, RolloutService, MaintenanceService.
	maps.Copy(m, clusterapi.Policy())
	// Phase 1 steps 8-9: Linux users and SSH keys, firewall.
	maps.Copy(m, accountsapi.Policy())
	maps.Copy(m, firewallapi.Policy())
	// Phase 2: Kubernetes clusters, provisioning, Helm, resources, nodes and
	// monitoring.
	maps.Copy(m, k8sapi.Policy())
	maps.Copy(m, provisioningapi.Policy())
	maps.Copy(m, helmapi.Policy())
	maps.Copy(m, k8sresourcesapi.Policy())
	maps.Copy(m, k8snodesapi.Policy())
	maps.Copy(m, k8smonitorapi.Policy())
	// Phase 3: containers and Compose stacks, API tokens, playbooks,
	// gameservers, backups and Velero, cluster type plugins.
	maps.Copy(m, containersapi.Policy())
	maps.Copy(m, apitokensapi.Policy())
	maps.Copy(m, playbooksapi.Policy())
	maps.Copy(m, gameserversapi.Policy())
	maps.Copy(m, backupsapi.Policy())
	maps.Copy(m, clusterpluginsapi.Policy())
	return m
}
