// Package api implements the Connect handlers of the panel API used by the
// frontend and (later) the CLI.
package api

import (
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"

	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// Policy returns the access policy for every API procedure. The auth interceptor
// denies procedures that are missing here (default deny); a test asserts that
// every procedure of the generated service descriptors has an entry.
func Policy() map[string]auth.Access {
	return map[string]auth.Access{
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
	}
}
