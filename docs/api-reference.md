# StoneSuite Backend — API Reference

> **Generated file — do not edit by hand.**
> Regenerate with `go run ./cmd/gen-apidocs`.
> Narrative and architecture live in [architecture-overview.md](architecture-overview.md).

796 endpoints across 7 surfaces, read from `main.go`.

## Auth posture at a glance

| Requires | Endpoints |
|---|---:|
| staff token + tenant | 680 |
| none (rate-limited) | 33 |
| portal token + tenant | 33 |
| staff token | 28 |
| none | 17 |
| portal token | 3 |
| customer token | 2 |

## Unauthenticated endpoints

Every endpoint reachable with no credential. Worth re-reading whenever this list grows.

| Method | Path | Notes |
|---|---|---|
| `ANY` | `/api` | no rate limit |
| `POST` | `/api/auth/forgot-password` | rate-limited per IP |
| `POST` | `/api/auth/identify` | rate-limited per IP |
| `POST` | `/api/auth/logout` | no rate limit |
| `POST` | `/api/auth/mfa/resend` | rate-limited per IP |
| `POST` | `/api/auth/mfa/verify` | rate-limited per IP |
| `POST` | `/api/auth/refresh` | rate-limited per IP |
| `POST` | `/api/auth/reset-password` | rate-limited per IP |
| `GET` | `/api/auth/reset-password/{token}` | no rate limit |
| `POST` | `/api/auth/saml/discover` | rate-limited per IP |
| `POST` | `/api/auth/saml/exchange` | rate-limited per IP |
| `POST` | `/api/auth/saml/{provider}/acs` | rate-limited per IP |
| `GET` | `/api/auth/saml/{provider}/initiate` | rate-limited per IP |
| `GET` | `/api/auth/saml/{provider}/logout-response` | rate-limited per IP |
| `POST` | `/api/auth/saml/{provider}/logout-response` | rate-limited per IP |
| `GET` | `/api/auth/saml/{provider}/metadata` | no rate limit |
| `GET` | `/api/auth/saml/{provider}/sp-info` | no rate limit |
| `POST` | `/api/auth/session/takeover` | rate-limited per IP |
| `ANY` | `/api/auth/tenant-login` | rate-limited per IP |
| `POST` | `/api/customer/auth/accept-invite` | rate-limited per IP |
| `POST` | `/api/customer/auth/login` | rate-limited per IP |
| `GET` | `/api/healthz` | no rate limit |
| `POST` | `/api/internal/automation/tick` | rate-limited per IP |
| `POST` | `/api/internal/email/inbound` | rate-limited per IP |
| `PUT` | `/api/internal/email/inbound/{ref}/attachments/{attachmentId}` | rate-limited per IP |
| `POST` | `/api/internal/usage/rollup` | rate-limited per IP |
| `GET` | `/api/metrics` | no rate limit |
| `ANY` | `/api/onboarding/apply` | no rate limit |
| `ANY` | `/api/onboarding/apply/` | no rate limit |
| `ANY` | `/api/onboarding/form-schema` | no rate limit |
| `ANY` | `/api/onboarding/lookups` | no rate limit |
| `ANY` | `/api/onboarding/set-password` | no rate limit |
| `ANY` | `/api/onboarding/set-password/` | no rate limit |
| `POST` | `/api/onboarding/user-invite/accept` | no rate limit |
| `GET` | `/api/onboarding/user-invite/{token}` | no rate limit |
| `POST` | `/api/platform/activate` | rate-limited per IP |
| `GET` | `/api/platform/setup/status` | no rate limit |
| `POST` | `/api/portal/auth/accept-invite` | rate-limited per IP |
| `POST` | `/api/portal/auth/forgot-password` | rate-limited per IP |
| `GET` | `/api/portal/auth/invite/{token}` | rate-limited per IP |
| `POST` | `/api/portal/auth/logout` | rate-limited per IP |
| `POST` | `/api/portal/auth/refresh` | rate-limited per IP |
| `POST` | `/api/portal/auth/reset-password` | rate-limited per IP |
| `GET` | `/api/portal/auth/reset-password/{token}` | rate-limited per IP |
| `GET` | `/api/readyz` | no rate limit |
| `POST` | `/api/webhooks/hubspot` | rate-limited per IP |
| `POST` | `/api/webhooks/quickbooks` | rate-limited per IP |
| `POST` | `/api/webhooks/ramp/{tenant}` | rate-limited per IP |
| `POST` | `/api/webhooks/square/{tenant}` | rate-limited per IP |
| `POST` | `/api/webhooks/stripe/{tenant}` | rate-limited per IP |

## `system` — 13 endpoints

Liveness, readiness and metrics. No credential.

### (root)

| Method | Path | Requires | Handler |
|---|---|---|---|
| `ANY` | `/api` | none | `json.NewEncoder` |
| `GET` | `/api/healthz` | none | `health.Healthz` |
| `GET` | `/api/metrics` | none | `` |
| `GET` | `/api/readyz` | none | `health.Readyz` |

### automation

| Method | Path | Requires | Handler |
|---|---|---|---|
| `POST` | `/api/internal/automation/tick` | none (rate-limited) | `automationOps.Tick` |

### email

| Method | Path | Requires | Handler |
|---|---|---|---|
| `POST` | `/api/internal/email/inbound` | none (rate-limited) | `recordEmailOps.Inbound` |
| `PUT` | `/api/internal/email/inbound/{ref}/attachments/{attachmentId}` | none (rate-limited) | `recordEmailOps.InboundAttachment` |

### hubspot

| Method | Path | Requires | Handler |
|---|---|---|---|
| `POST` | `/api/webhooks/hubspot` | none (rate-limited) | `hubspotWebhookOps.Receive` |

### quickbooks

| Method | Path | Requires | Handler |
|---|---|---|---|
| `POST` | `/api/webhooks/quickbooks` | none (rate-limited) | `qboWebhookOps.Receive` |

### ramp

| Method | Path | Requires | Handler |
|---|---|---|---|
| `POST` | `/api/webhooks/ramp/{tenant}` | none (rate-limited) | `rampWebhookOps.Receive` |

### square

| Method | Path | Requires | Handler |
|---|---|---|---|
| `POST` | `/api/webhooks/square/{tenant}` | none (rate-limited) | `squareWebhookOps.Receive` |

### stripe

| Method | Path | Requires | Handler |
|---|---|---|---|
| `POST` | `/api/webhooks/stripe/{tenant}` | none (rate-limited) | `stripeWebhookOps.Receive` |

### usage

| Method | Path | Requires | Handler |
|---|---|---|---|
| `POST` | `/api/internal/usage/rollup` | none (rate-limited) | `usageRollupOps.Rollup` |

## `auth` — 25 endpoints

Staff sign-in, session rotation, password reset and SAML SSO.

### change-password

| Method | Path | Requires | Handler |
|---|---|---|---|
| `POST` | `/api/auth/change-password` | staff token | `tenantOps.ChangePassword` |

### forgot-password

| Method | Path | Requires | Handler |
|---|---|---|---|
| `POST` | `/api/auth/forgot-password` | none (rate-limited) | `tenantOps.ForgotPassword` |

### identify

| Method | Path | Requires | Handler |
|---|---|---|---|
| `POST` | `/api/auth/identify` | none (rate-limited) | `tenantOps.Identify` |

### logout

| Method | Path | Requires | Handler |
|---|---|---|---|
| `POST` | `/api/auth/logout` | none | `tenantOps.Logout` |

### mfa

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/auth/mfa` | staff token | `tenantOps.MFAStatus` |
| `POST` | `/api/auth/mfa/disable` | staff token | `tenantOps.MFADisable` |
| `POST` | `/api/auth/mfa/enable/confirm` | staff token | `tenantOps.MFAEnableConfirm` |
| `POST` | `/api/auth/mfa/enable/start` | staff token | `tenantOps.MFAEnableStart` |
| `POST` | `/api/auth/mfa/resend` | none (rate-limited) | `tenantOps.MFAResend` |
| `POST` | `/api/auth/mfa/verify` | none (rate-limited) | `tenantOps.MFAVerify` |

### refresh

| Method | Path | Requires | Handler |
|---|---|---|---|
| `POST` | `/api/auth/refresh` | none (rate-limited) | `tenantOps.RefreshSession` |

### reset-password

| Method | Path | Requires | Handler |
|---|---|---|---|
| `POST` | `/api/auth/reset-password` | none (rate-limited) | `tenantOps.ResetPassword` |
| `GET` | `/api/auth/reset-password/{token}` | none | `tenantOps.ValidateResetToken` |

### saml

| Method | Path | Requires | Handler |
|---|---|---|---|
| `POST` | `/api/auth/saml/discover` | none (rate-limited) | `samlAuth.Discover` |
| `POST` | `/api/auth/saml/exchange` | none (rate-limited) | `samlAuth.Exchange` |
| `POST` | `/api/auth/saml/{provider}/acs` | none (rate-limited) | `samlAuth.ACS` |
| `GET` | `/api/auth/saml/{provider}/initiate` | none (rate-limited) | `samlAuth.Initiate` |
| `POST` | `/api/auth/saml/{provider}/logout` | staff token + tenant | `samlAuth.Logout` |
| `GET` | `/api/auth/saml/{provider}/logout-response` | none (rate-limited) | `samlAuth.LogoutResponse` |
| `POST` | `/api/auth/saml/{provider}/logout-response` | none (rate-limited) | `samlAuth.LogoutResponse` |
| `GET` | `/api/auth/saml/{provider}/metadata` | none | `samlAuth.Metadata` |
| `GET` | `/api/auth/saml/{provider}/sp-info` | none | `samlAuth.SPInfo` |

### session

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/auth/session` | staff token | `tenantOps.SessionStatus` |
| `POST` | `/api/auth/session/takeover` | none (rate-limited) | `tenantOps.SessionTakeover` |

### tenant-login

| Method | Path | Requires | Handler |
|---|---|---|---|
| `ANY` | `/api/auth/tenant-login` | none (rate-limited) | `tenantOps.TenantLogin` |

## `onboarding` — 8 endpoints

Public tenant onboarding and workspace-user invitations.

### apply

| Method | Path | Requires | Handler |
|---|---|---|---|
| `ANY` | `/api/onboarding/apply` | none | `tenantOps.SubmitApply` |
| `ANY` | `/api/onboarding/apply/` | none | `tenantOps.GetApply` |

### form-schema

| Method | Path | Requires | Handler |
|---|---|---|---|
| `ANY` | `/api/onboarding/form-schema` | none | `tenantOps.FormSchema` |

### lookups

| Method | Path | Requires | Handler |
|---|---|---|---|
| `ANY` | `/api/onboarding/lookups` | none | `tenantOps.OnboardingLookups` |

### set-password

| Method | Path | Requires | Handler |
|---|---|---|---|
| `ANY` | `/api/onboarding/set-password` | none | `tenantOps.SetPassword` |
| `ANY` | `/api/onboarding/set-password/` | none | `tenantOps.GetSetPassword` |

### user-invite

| Method | Path | Requires | Handler |
|---|---|---|---|
| `POST` | `/api/onboarding/user-invite/accept` | none | `userOps.AcceptUserInvite` |
| `GET` | `/api/onboarding/user-invite/{token}` | none | `userOps.GetUserInvite` |

## `portal` — 43 endpoints

Customer portal — scoped read access, invitations, workspace switching.

### auth

| Method | Path | Requires | Handler |
|---|---|---|---|
| `POST` | `/api/portal/auth/accept-invite` | none (rate-limited) | `portalAuthOps.AcceptInvite` |
| `POST` | `/api/portal/auth/change-password` | portal token | `portalAuthOps.ChangePassword` |
| `POST` | `/api/portal/auth/forgot-password` | none (rate-limited) | `portalAuthOps.ForgotPassword` |
| `GET` | `/api/portal/auth/invite/{token}` | none (rate-limited) | `portalAuthOps.GetInvite` |
| `POST` | `/api/portal/auth/logout` | none (rate-limited) | `portalAuthOps.Logout` |
| `POST` | `/api/portal/auth/refresh` | none (rate-limited) | `portalAuthOps.Refresh` |
| `POST` | `/api/portal/auth/reset-password` | none (rate-limited) | `portalAuthOps.ResetPassword` |
| `GET` | `/api/portal/auth/reset-password/{token}` | none (rate-limited) | `portalAuthOps.ValidateResetToken` |
| `POST` | `/api/portal/auth/switch-workspace` | portal token | `portalAuthOps.SwitchWorkspace` |

### created-orders

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/portal/created-orders` | portal token + tenant | `portalCreatedOrderOps.List` |
| `POST` | `/api/portal/created-orders` | portal token + tenant | `portalCreatedOrderOps.Create` |
| `GET` | `/api/portal/created-orders/{id}` | portal token + tenant | `portalCreatedOrderOps.Get` |
| `PUT` | `/api/portal/created-orders/{id}` | portal token + tenant | `portalCreatedOrderOps.Update` |

### fabrication-jobs

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/portal/fabrication-jobs/{uuid}/templates/{revision}` | portal token + tenant | `portalDocOps.GetFabricationTemplate` |
| `POST` | `/api/portal/fabrication-jobs/{uuid}/templates/{revision}/approve` | portal token + tenant | `portalDocOps.ApproveFabricationTemplate` |

### feedback

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/portal/feedback` | portal token + tenant | `feedbackOps.ListMine` |
| `POST` | `/api/portal/feedback` | portal token + tenant | `feedbackOps.Submit` |
| `POST` | `/api/portal/feedback/mark-seen` | portal token + tenant | `feedbackOps.MarkSeen` |
| `GET` | `/api/portal/feedback/unread-count` | portal token + tenant | `feedbackOps.UnreadCount` |
| `GET` | `/api/portal/feedback/{id}` | portal token + tenant | `feedbackOps.Get` |
| `POST` | `/api/portal/feedback/{id}/attachments` | portal token + tenant | `feedbackOps.ConfirmAttachments` |
| `POST` | `/api/portal/feedback/{id}/attachments/presign` | portal token + tenant | `feedbackOps.PresignAttachments` |
| `GET` | `/api/portal/feedback/{id}/attachments/{attachmentId}/download` | portal token + tenant | `feedbackOps.DownloadAttachment` |
| `POST` | `/api/portal/feedback/{id}/comments` | portal token + tenant | `feedbackOps.AddComment` |

### invoices

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/portal/invoices` | portal token + tenant | `portalDocOps.ListInvoices` |
| `POST` | `/api/portal/invoices/search` | portal token + tenant | `portalDocOps.SearchInvoices` |
| `GET` | `/api/portal/invoices/{uuid}` | portal token + tenant | `portalDocOps.GetInvoice` |
| `ANY` | `/api/portal/invoices/{uuid}/messages` | portal token + tenant | `portalDocOps.MessagesFor` |
| `GET` | `/api/portal/invoices/{uuid}/pay-link` | portal token + tenant | `portalDocOps.InvoicePayLink` |

### me

| Method | Path | Requires | Handler |
|---|---|---|---|
| `ANY` | `/api/portal/me` | portal token + tenant | `portalDocOps.Me` |

### payments

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/portal/payments` | portal token + tenant | `portalDocOps.ListPayments` |
| `POST` | `/api/portal/payments/search` | portal token + tenant | `portalDocOps.SearchPayments` |
| `GET` | `/api/portal/payments/{uuid}` | portal token + tenant | `portalDocOps.GetPayment` |
| `ANY` | `/api/portal/payments/{uuid}/messages` | portal token + tenant | `portalDocOps.MessagesFor` |

### refunds

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/portal/refunds` | portal token + tenant | `portalDocOps.ListRefunds` |
| `POST` | `/api/portal/refunds/search` | portal token + tenant | `portalDocOps.SearchRefunds` |
| `GET` | `/api/portal/refunds/{uuid}` | portal token + tenant | `portalDocOps.GetRefund` |
| `ANY` | `/api/portal/refunds/{uuid}/messages` | portal token + tenant | `portalDocOps.MessagesFor` |

### sales-orders

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/portal/sales-orders` | portal token + tenant | `portalDocOps.ListSalesOrders` |
| `POST` | `/api/portal/sales-orders/search` | portal token + tenant | `portalDocOps.SearchSalesOrders` |
| `GET` | `/api/portal/sales-orders/{uuid}` | portal token + tenant | `portalDocOps.GetSalesOrder` |
| `ANY` | `/api/portal/sales-orders/{uuid}/messages` | portal token + tenant | `portalDocOps.MessagesFor` |

### workspaces

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/portal/workspaces` | portal token | `portalAuthOps.Workspaces` |

## `customer` — 4 endpoints

Second customer surface from PR #140. See the overlap note in architecture-overview.md.

### auth

| Method | Path | Requires | Handler |
|---|---|---|---|
| `POST` | `/api/customer/auth/accept-invite` | none (rate-limited) | `customerAuthOps.AcceptInvite` |
| `POST` | `/api/customer/auth/login` | none (rate-limited) | `customerAuthOps.Login` |

### notes

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/customer/notes` | customer token | `customerPortal.ListMyNotes` |
| `POST` | `/api/customer/notes` | customer token | `customerPortal.CreateNote` |

## `platform` — 24 endpoints

Platform-admin operations across tenants.

### activate

| Method | Path | Requires | Handler |
|---|---|---|---|
| `POST` | `/api/platform/activate` | none (rate-limited) | `tenantOps.Activate` |

### ai

| Method | Path | Requires | Handler |
|---|---|---|---|
| `POST` | `/api/platform/ai/reindex-help` | staff token | `aiOps.ReindexHelp` |
| `GET` | `/api/platform/ai/settings` | staff token | `aiOps.GetPlatformSettings` |
| `PUT` | `/api/platform/ai/settings` | staff token | `aiOps.UpdatePlatformSettings` |

### automation

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/platform/automation` | staff token | `automationPlatformOps.Get` |
| `PUT` | `/api/platform/automation` | staff token | `automationPlatformOps.Update` |

### feedback

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/platform/feedback` | staff token | `feedbackAdminOps.List` |
| `GET` | `/api/platform/feedback/stats` | staff token | `feedbackAdminOps.Stats` |
| `GET` | `/api/platform/feedback/{id}` | staff token | `feedbackAdminOps.Get` |
| `PATCH` | `/api/platform/feedback/{id}` | staff token | `feedbackAdminOps.Patch` |
| `GET` | `/api/platform/feedback/{id}/attachments/{attachmentId}/download` | staff token | `feedbackAdminOps.DownloadAttachment` |
| `POST` | `/api/platform/feedback/{id}/comments` | staff token | `feedbackAdminOps.AddComment` |

### invites

| Method | Path | Requires | Handler |
|---|---|---|---|
| `ANY` | `/api/platform/invites` | staff token | `tenantOps.InviteCustomer` |

### setup

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/platform/setup/status` | none | `tenantOps.SetupStatus` |

### system-health

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/platform/system-health` | staff token | `systemHealthOps.Get` |

### tenants

| Method | Path | Requires | Handler |
|---|---|---|---|
| `ANY` | `/api/platform/tenants` | staff token | `tenantOps.CreateTenant` |
| `ANY` | `/api/platform/tenants/` | staff token | `tenantOps.TenantLifecycle` |
| `POST` | `/api/platform/tenants/{id}/repair-bucket` | staff token | `tenantOps.RepairBucket` |
| `POST` | `/api/platform/tenants/{id}/repair-cors` | staff token | `tenantOps.RepairBucketCORS` |
| `PUT` | `/api/platform/tenants/{id}/single-session` | staff token | `tenantOps.SetSingleSession` |

### usage

| Method | Path | Requires | Handler |
|---|---|---|---|
| `POST` | `/api/platform/usage/alerts/{alertId}/ack` | staff token | `platformUsageOps.Ack` |
| `GET` | `/api/platform/usage/overview` | staff token | `platformUsageOps.Overview` |
| `GET` | `/api/platform/usage/tenants/{tenantId}` | staff token | `platformUsageOps.TenantDetail` |
| `GET` | `/api/platform/usage/watchlist` | staff token | `platformUsageOps.Watchlist` |

## `tenant` — 679 endpoints

The staff application. Every route requires a JWT and resolves a tenant database.

### actions

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/actions` | staff token + tenant | `proposedActionOps.List` |
| `GET` | `/api/tenant/actions/{id}` | staff token + tenant | `proposedActionOps.Get` |
| `POST` | `/api/tenant/actions/{id}/cancel` | staff token + tenant | `proposedActionOps.Cancel` |
| `POST` | `/api/tenant/actions/{id}/confirm` | staff token + tenant | `proposedActionOps.Confirm` |

### admin

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/admin/design-version` | staff token + tenant | `crmAdminOps.GetDesignVersion` |
| `POST` | `/api/tenant/admin/design-version` | staff token + tenant | `crmAdminOps.SetDesignVersion` |

### ai

| Method | Path | Requires | Handler |
|---|---|---|---|
| `POST` | `/api/tenant/ai/ask` | staff token + tenant | `aiOps.Ask` |
| `POST` | `/api/tenant/ai/ask/stream` | staff token + tenant | `aiOps.AskStream` |
| `GET` | `/api/tenant/ai/conversations` | staff token + tenant | `convOps.List` |
| `POST` | `/api/tenant/ai/conversations` | staff token + tenant | `convOps.Create` |
| `DELETE` | `/api/tenant/ai/conversations/{id}` | staff token + tenant | `convOps.Delete` |
| `GET` | `/api/tenant/ai/conversations/{id}` | staff token + tenant | `convOps.Get` |
| `POST` | `/api/tenant/ai/reindex` | staff token + tenant | `aiOps.Reindex` |
| `PUT` | `/api/tenant/ai/settings` | staff token + tenant | `aiOps.UpdateSettings` |
| `GET` | `/api/tenant/ai/status` | staff token + tenant | `aiOps.Status` |
| `POST` | `/api/tenant/ai/warm` | staff token + tenant | `aiOps.Warm` |

### anomalies

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/anomalies` | staff token + tenant | `anomalyOps.List` |
| `POST` | `/api/tenant/anomalies/scan` | staff token + tenant | `anomalyOps.ScanNow` |
| `PATCH` | `/api/tenant/anomalies/{uuid}` | staff token + tenant | `anomalyOps.UpdateStatus` |

### approvals

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/approvals/inbox` | staff token + tenant | `approvalInboxOps.List` |

### audit

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/audit` | staff token + tenant | `auditOps.ListAudit` |

### auth

| Method | Path | Requires | Handler |
|---|---|---|---|
| `POST` | `/api/tenant/auth/switch-role` | staff token + tenant | `rbac.SwitchRole` |

### automation

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/automation/deliveries` | staff token + tenant | `automationDeliveryOps.List` |
| `GET` | `/api/tenant/automation/digest/me` | staff token + tenant | `digestOps.Get` |
| `PUT` | `/api/tenant/automation/digest/me` | staff token + tenant | `digestOps.Put` |
| `GET` | `/api/tenant/automation/rules` | staff token + tenant | `automationRuleOps.List` |
| `PUT` | `/api/tenant/automation/rules/{key}` | staff token + tenant | `automationRuleOps.SetEnabled` |
| `POST` | `/api/tenant/automation/rules/{key}/preview` | staff token + tenant | `controllers.NewAutomationPreviewOps` |
| `GET` | `/api/tenant/automation/settings` | staff token + tenant | `automationSettingsOps.Get` |
| `PUT` | `/api/tenant/automation/settings` | staff token + tenant | `automationSettingsOps.Put` |

### company-locations

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/company-locations` | staff token + tenant | `companyLocationOps.List` |
| `POST` | `/api/tenant/company-locations` | staff token + tenant | `companyLocationOps.Create` |
| `DELETE` | `/api/tenant/company-locations/{id}` | staff token + tenant | `companyLocationOps.Delete` |
| `PATCH` | `/api/tenant/company-locations/{id}` | staff token + tenant | `companyLocationOps.Update` |
| `POST` | `/api/tenant/company-locations/{id}/default` | staff token + tenant | `companyLocationOps.SetDefault` |

### company-profile

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/company-profile` | staff token + tenant | `companyProfileOps.GetProfile` |
| `PUT` | `/api/tenant/company-profile` | staff token + tenant | `companyProfileOps.UpdateProfile` |
| `DELETE` | `/api/tenant/company-profile/logo` | staff token + tenant | `companyProfileOps.DeleteLogo` |
| `PUT` | `/api/tenant/company-profile/logo` | staff token + tenant | `companyProfileOps.UploadLogo` |

### config

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/config/approvers` | staff token + tenant | `crmAdminOps.ListApprovers` |
| `POST` | `/api/tenant/config/approvers` | staff token + tenant | `crmAdminOps.CreateApprover` |
| `DELETE` | `/api/tenant/config/approvers/{id}` | staff token + tenant | `crmAdminOps.DeleteApprover` |
| `PUT` | `/api/tenant/config/fabrication-approval-policy` | staff token + tenant | `wf.SetFabricationApprovalPolicy` |

### credit-memos

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/credit-memos` | staff token + tenant | `cmOps.List` |
| `POST` | `/api/tenant/credit-memos` | staff token + tenant | `cmOps.Create` |
| `POST` | `/api/tenant/credit-memos/search` | staff token + tenant | `cmOps.Search` |
| `DELETE` | `/api/tenant/credit-memos/{uuid}` | staff token + tenant | `cmOps.Delete` |
| `GET` | `/api/tenant/credit-memos/{uuid}` | staff token + tenant | `cmOps.Get` |
| `PATCH` | `/api/tenant/credit-memos/{uuid}` | staff token + tenant | `cmOps.Update` |
| `POST` | `/api/tenant/credit-memos/{uuid}/apply` | staff token + tenant | `cmOps.Apply` |
| `POST` | `/api/tenant/credit-memos/{uuid}/approve` | staff token + tenant | `cmOps.Approve` |
| `GET` | `/api/tenant/credit-memos/{uuid}/audit` | staff token + tenant | `cmOps.Audit` |
| `GET` | `/api/tenant/credit-memos/{uuid}/refunds` | staff token + tenant | `cmOps.Refunds` |
| `POST` | `/api/tenant/credit-memos/{uuid}/reject` | staff token + tenant | `cmOps.Reject` |
| `POST` | `/api/tenant/credit-memos/{uuid}/transition` | staff token + tenant | `cmOps.Transition` |
| `POST` | `/api/tenant/credit-memos/{uuid}/unapply` | staff token + tenant | `cmOps.Unapply` |

### crm

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/crm/customer/records/{id}/notes` | staff token + tenant | `customerNoteStaff.List` |
| `DELETE` | `/api/tenant/crm/customer/records/{id}/notes/{noteId}` | staff token + tenant | `customerNoteStaff.Delete` |
| `PATCH` | `/api/tenant/crm/customer/records/{id}/notes/{noteId}` | staff token + tenant | `customerNoteStaff.UpdateStatus` |
| `POST` | `/api/tenant/crm/customer/records/{id}/portal-invite` | staff token + tenant | `customerPortalAdmin.PortalInvite` |
| `GET` | `/api/tenant/crm/customer/records/{id}/transactions` | staff token + tenant | `custTxOps.List` |
| `GET` | `/api/tenant/crm/customer/records/{id}/transactions/summary` | staff token + tenant | `custTxOps.Summary` |
| `GET` | `/api/tenant/crm/lookups` | staff token + tenant | `crmLookups.GetLookups` |
| `GET` | `/api/tenant/crm/statuses` | staff token + tenant | `crm.AllStatuses` |
| `GET` | `/api/tenant/crm/{workflowKey}/approvals/pending` | staff token + tenant | `crm.PendingApprovals` |
| `GET` | `/api/tenant/crm/{workflowKey}/records` | staff token + tenant | `crm.ListRecords` |
| `POST` | `/api/tenant/crm/{workflowKey}/records` | staff token + tenant | `crm.CreateRecord` |
| `POST` | `/api/tenant/crm/{workflowKey}/records/search` | staff token + tenant | `crm.SearchRecords` |
| `DELETE` | `/api/tenant/crm/{workflowKey}/records/{id}` | staff token + tenant | `crm.DeleteRecord` |
| `GET` | `/api/tenant/crm/{workflowKey}/records/{id}` | staff token + tenant | `crm.GetRecord` |
| `PATCH` | `/api/tenant/crm/{workflowKey}/records/{id}` | staff token + tenant | `crm.UpdateRecord` |
| `GET` | `/api/tenant/crm/{workflowKey}/records/{id}/activities` | staff token + tenant | `crmActivity.List` |
| `POST` | `/api/tenant/crm/{workflowKey}/records/{id}/activities` | staff token + tenant | `crmActivity.Create` |
| `DELETE` | `/api/tenant/crm/{workflowKey}/records/{id}/activities/{activityId}` | staff token + tenant | `crmActivity.Delete` |
| `PATCH` | `/api/tenant/crm/{workflowKey}/records/{id}/activities/{activityId}` | staff token + tenant | `crmActivity.Update` |
| `POST` | `/api/tenant/crm/{workflowKey}/records/{id}/approve` | staff token + tenant | `crm.ApproveRecord` |
| `GET` | `/api/tenant/crm/{workflowKey}/records/{id}/audit` | staff token + tenant | `crm.RecordAudit` |
| `POST` | `/api/tenant/crm/{workflowKey}/records/{id}/convert` | staff token + tenant | `crm.ConvertRecord` |
| `POST` | `/api/tenant/crm/{workflowKey}/records/{id}/reject` | staff token + tenant | `crm.RejectRecord` |
| `POST` | `/api/tenant/crm/{workflowKey}/records/{id}/transition` | staff token + tenant | `crm.TransitionRecord` |
| `GET` | `/api/tenant/crm/{workflowKey}/records/{id}/transitions` | staff token + tenant | `crm.AvailableTransitions` |
| `GET` | `/api/tenant/crm/{workflowKey}/statuses` | staff token + tenant | `crm.WorkflowStatuses` |

### customers

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/customers/{customerUuid}/portal-users` | staff token + tenant | `portalAccessOps.ListPortalUsers` |
| `POST` | `/api/tenant/customers/{customerUuid}/portal-users` | staff token + tenant | `portalAccessOps.CreatePortalUser` |
| `DELETE` | `/api/tenant/customers/{customerUuid}/portal-users/{id}` | staff token + tenant | `portalAccessOps.RevokePortalUser` |
| `POST` | `/api/tenant/customers/{customerUuid}/portal-users/{id}/resend` | staff token + tenant | `portalAccessOps.ResendPortalInvite` |
| `POST` | `/api/tenant/customers/{customerUuid}/portal-users/{id}/resume` | staff token + tenant | `portalAccessOps.ResumePortalUser` |
| `POST` | `/api/tenant/customers/{customerUuid}/portal-users/{id}/suspend` | staff token + tenant | `portalAccessOps.SuspendPortalUser` |

### dashboard

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/dashboard/widgets/accounting-snapshot/data` | staff token + tenant | `dashboardUI.AccountingSnapshot` |
| `GET` | `/api/tenant/dashboard/widgets/ar-outstanding/data` | staff token + tenant | `dashboardUI.ArOutstanding` |
| `GET` | `/api/tenant/dashboard/widgets/inventory-alerts/data` | staff token + tenant | `dashboardUI.InventoryAlerts` |
| `GET` | `/api/tenant/dashboard/widgets/kpi-strip/data` | staff token + tenant | `dashboardUI.KpiStrip` |
| `GET` | `/api/tenant/dashboard/widgets/material-consumption/data` | staff token + tenant | `dashboardUI.MaterialConsumption` |
| `GET` | `/api/tenant/dashboard/widgets/me` | staff token + tenant | `dashboardUI.Me` |
| `GET` | `/api/tenant/dashboard/widgets/pipeline-donut/data` | staff token + tenant | `dashboardUI.PipelineMix` |
| `GET` | `/api/tenant/dashboard/widgets/purchases-status/data` | staff token + tenant | `dashboardUI.PurchasesStatus` |
| `GET` | `/api/tenant/dashboard/widgets/recent-records/data` | staff token + tenant | `dashboardUI.RecentRecords` |
| `ANY` | `/api/tenant/dashboard/widgets/roles` | staff token + tenant | `dashboardUI.RoleAllocations` |
| `GET` | `/api/tenant/dashboard/widgets/sales-orders-snapshot/data` | staff token + tenant | `dashboardUI.SalesOrdersSnapshot` |
| `GET` | `/api/tenant/dashboard/widgets/top-customers/data` | staff token + tenant | `dashboardUI.TopCustomers` |

### document-extractions

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/document-extractions` | staff token + tenant | `docExtractOps.List` |
| `POST` | `/api/tenant/document-extractions` | staff token + tenant | `docExtractOps.Create` |
| `GET` | `/api/tenant/document-extractions/{id}` | staff token + tenant | `docExtractOps.Get` |
| `POST` | `/api/tenant/document-extractions/{id}/complete` | staff token + tenant | `docExtractOps.Complete` |
| `POST` | `/api/tenant/document-extractions/{id}/discard` | staff token + tenant | `docExtractOps.Discard` |
| `POST` | `/api/tenant/document-extractions/{id}/notify` | staff token + tenant | `docExtractOps.Notify` |
| `POST` | `/api/tenant/document-extractions/{id}/presign` | staff token + tenant | `docExtractOps.Presign` |
| `POST` | `/api/tenant/document-extractions/{id}/proposed-entities/{key}/propose` | staff token + tenant | `docExtractOps.ProposeEntity` |
| `POST` | `/api/tenant/document-extractions/{id}/start` | staff token + tenant | `docExtractOps.Start` |

### employees

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/employees` | staff token + tenant | `cfgEmp.List` |
| `POST` | `/api/tenant/employees` | staff token + tenant | `cfgEmp.Create` |
| `POST` | `/api/tenant/employees/search` | staff token + tenant | `cfgEmp.Search` |
| `GET` | `/api/tenant/employees/{uuid}` | staff token + tenant | `cfgEmp.Get` |
| `PATCH` | `/api/tenant/employees/{uuid}` | staff token + tenant | `cfgEmp.Update` |
| `POST` | `/api/tenant/employees/{uuid}/approve` | staff token + tenant | `cfgEmp.Approve` |
| `GET` | `/api/tenant/employees/{uuid}/history` | staff token + tenant | `cfgEmp.History` |
| `POST` | `/api/tenant/employees/{uuid}/reject` | staff token + tenant | `cfgEmp.Reject` |
| `POST` | `/api/tenant/employees/{uuid}/transition` | staff token + tenant | `cfgEmp.Transition` |

### estimates

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/estimates` | staff token + tenant | `est.List` |
| `POST` | `/api/tenant/estimates` | staff token + tenant | `est.Create` |
| `POST` | `/api/tenant/estimates/search` | staff token + tenant | `est.Search` |
| `DELETE` | `/api/tenant/estimates/{uuid}` | staff token + tenant | `est.Delete` |
| `GET` | `/api/tenant/estimates/{uuid}` | staff token + tenant | `est.Get` |
| `PATCH` | `/api/tenant/estimates/{uuid}` | staff token + tenant | `est.Update` |
| `POST` | `/api/tenant/estimates/{uuid}/approve` | staff token + tenant | `est.Approve` |
| `GET` | `/api/tenant/estimates/{uuid}/audit` | staff token + tenant | `est.Audit` |
| `POST` | `/api/tenant/estimates/{uuid}/convert` | staff token + tenant | `est.Convert` |
| `POST` | `/api/tenant/estimates/{uuid}/reject` | staff token + tenant | `est.Reject` |
| `POST` | `/api/tenant/estimates/{uuid}/transition` | staff token + tenant | `est.Transition` |

### expenses

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/expenses` | staff token + tenant | `expOps.List` |
| `POST` | `/api/tenant/expenses` | staff token + tenant | `expOps.Create` |
| `GET` | `/api/tenant/expenses/billable` | staff token + tenant | `expOps.Billable` |
| `GET` | `/api/tenant/expenses/categories` | staff token + tenant | `expOps.Categories` |
| `GET` | `/api/tenant/expenses/claimants` | staff token + tenant | `expOps.Claimants` |
| `POST` | `/api/tenant/expenses/search` | staff token + tenant | `expOps.Search` |
| `DELETE` | `/api/tenant/expenses/{uuid}` | staff token + tenant | `expOps.Delete` |
| `GET` | `/api/tenant/expenses/{uuid}` | staff token + tenant | `expOps.Get` |
| `PATCH` | `/api/tenant/expenses/{uuid}` | staff token + tenant | `expOps.Update` |
| `POST` | `/api/tenant/expenses/{uuid}/approve` | staff token + tenant | `expOps.Approve` |
| `GET` | `/api/tenant/expenses/{uuid}/audit` | staff token + tenant | `expOps.Audit` |
| `POST` | `/api/tenant/expenses/{uuid}/create-bill` | staff token + tenant | `expOps.CreateBill` |
| `POST` | `/api/tenant/expenses/{uuid}/reject` | staff token + tenant | `expOps.Reject` |
| `POST` | `/api/tenant/expenses/{uuid}/transition` | staff token + tenant | `expOps.Transition` |

### fabrication-jobs

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/fabrication-jobs` | staff token + tenant | `fj.List` |
| `POST` | `/api/tenant/fabrication-jobs` | staff token + tenant | `fj.Create` |
| `POST` | `/api/tenant/fabrication-jobs/search` | staff token + tenant | `fj.Search` |
| `DELETE` | `/api/tenant/fabrication-jobs/{uuid}` | staff token + tenant | `fj.Delete` |
| `GET` | `/api/tenant/fabrication-jobs/{uuid}` | staff token + tenant | `fj.Get` |
| `PATCH` | `/api/tenant/fabrication-jobs/{uuid}` | staff token + tenant | `fj.Update` |
| `POST` | `/api/tenant/fabrication-jobs/{uuid}/approve` | staff token + tenant | `fj.Approve` |
| `PUT` | `/api/tenant/fabrication-jobs/{uuid}/fabrication/status` | staff token + tenant | `fj.Transition` |
| `POST` | `/api/tenant/fabrication-jobs/{uuid}/hold` | staff token + tenant | `fj.Hold` |
| `GET` | `/api/tenant/fabrication-jobs/{uuid}/install-appointments` | staff token + tenant | `installSched.ListForJob` |
| `POST` | `/api/tenant/fabrication-jobs/{uuid}/material-allocations` | staff token + tenant | `fj.AllocateMaterial` |
| `POST` | `/api/tenant/fabrication-jobs/{uuid}/material-releases` | staff token + tenant | `fj.ReleaseMaterial` |
| `GET` | `/api/tenant/fabrication-jobs/{uuid}/materials` | staff token + tenant | `fj.JobMaterials` |
| `POST` | `/api/tenant/fabrication-jobs/{uuid}/pieces` | staff token + tenant | `fj.AddPiece` |
| `DELETE` | `/api/tenant/fabrication-jobs/{uuid}/pieces/{pieceUuid}` | staff token + tenant | `fj.RemovePiece` |
| `PATCH` | `/api/tenant/fabrication-jobs/{uuid}/pieces/{pieceUuid}` | staff token + tenant | `fj.UpdatePiece` |
| `GET` | `/api/tenant/fabrication-jobs/{uuid}/procurement-action` | staff token + tenant | `fj.ProcurementAction` |
| `POST` | `/api/tenant/fabrication-jobs/{uuid}/resume` | staff token + tenant | `fj.Resume` |
| `GET` | `/api/tenant/fabrication-jobs/{uuid}/shortage-purchase-orders` | staff token + tenant | `fj.ProcurementOrders` |
| `POST` | `/api/tenant/fabrication-jobs/{uuid}/shortage-purchase-orders` | staff token + tenant | `fj.CreateShortagePurchase` |
| `GET` | `/api/tenant/fabrication-jobs/{uuid}/slabs` | staff token + tenant | `fj.JobSlabs` |
| `POST` | `/api/tenant/fabrication-jobs/{uuid}/slabs` | staff token + tenant | `fj.AllocateSlab` |
| `DELETE` | `/api/tenant/fabrication-jobs/{uuid}/slabs/{slabUuid}` | staff token + tenant | `fj.DeallocateSlab` |
| `POST` | `/api/tenant/fabrication-jobs/{uuid}/slabs/{slabUuid}/disposition` | staff token + tenant | `fj.Disposition` |
| `GET` | `/api/tenant/fabrication-jobs/{uuid}/steps` | staff token + tenant | `fj.Steps` |
| `PATCH` | `/api/tenant/fabrication-jobs/{uuid}/steps/{stepCode}` | staff token + tenant | `fj.UpdateStep` |
| `GET` | `/api/tenant/fabrication-jobs/{uuid}/templates` | staff token + tenant | `fj.Templates` |
| `POST` | `/api/tenant/fabrication-jobs/{uuid}/templates` | staff token + tenant | `fj.SubmitTemplate` |
| `POST` | `/api/tenant/fabrication-jobs/{uuid}/templates/{revision}/customer-approval` | staff token + tenant | `fj.RecordTemplateCustomerApproval` |
| `POST` | `/api/tenant/fabrication-jobs/{uuid}/templates/{revision}/decision` | staff token + tenant | `fj.DecideTemplate` |
| `GET` | `/api/tenant/fabrication-jobs/{uuid}/wip-options` | staff token + tenant | `fj.WIPOptions` |
| `POST` | `/api/tenant/fabrication-jobs/{uuid}/wip-transfers` | staff token + tenant | `fj.TransferMaterialToWIP` |

### feedback

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/feedback` | staff token + tenant | `feedbackOps.ListMine` |
| `POST` | `/api/tenant/feedback` | staff token + tenant | `feedbackOps.Submit` |
| `POST` | `/api/tenant/feedback/mark-seen` | staff token + tenant | `feedbackOps.MarkSeen` |
| `GET` | `/api/tenant/feedback/unread-count` | staff token + tenant | `feedbackOps.UnreadCount` |
| `GET` | `/api/tenant/feedback/{id}` | staff token + tenant | `feedbackOps.Get` |
| `POST` | `/api/tenant/feedback/{id}/attachments` | staff token + tenant | `feedbackOps.ConfirmAttachments` |
| `POST` | `/api/tenant/feedback/{id}/attachments/presign` | staff token + tenant | `feedbackOps.PresignAttachments` |
| `GET` | `/api/tenant/feedback/{id}/attachments/{attachmentId}/download` | staff token + tenant | `feedbackOps.DownloadAttachment` |
| `POST` | `/api/tenant/feedback/{id}/comments` | staff token + tenant | `feedbackOps.AddComment` |

### finance

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/finance/account-defaults` | staff token + tenant | `coa.Defaults` |
| `PATCH` | `/api/tenant/finance/account-defaults/{slotKey}` | staff token + tenant | `coa.RepointDefault` |
| `GET` | `/api/tenant/finance/accounting-calendar` | staff token + tenant | `apOps.Calendar` |
| `POST` | `/api/tenant/finance/accounting-calendar/setup` | staff token + tenant | `apOps.Setup` |
| `GET` | `/api/tenant/finance/accounting-periods` | staff token + tenant | `apOps.List` |
| `POST` | `/api/tenant/finance/accounting-periods/close` | staff token + tenant | `apOps.Close` |
| `GET` | `/api/tenant/finance/accounting-periods/current` | staff token + tenant | `apOps.Current` |
| `POST` | `/api/tenant/finance/accounting-periods/lock-ap` | staff token + tenant | `apOps.LockAP` |
| `POST` | `/api/tenant/finance/accounting-periods/lock-ar` | staff token + tenant | `apOps.LockAR` |
| `POST` | `/api/tenant/finance/accounting-periods/lock-gl` | staff token + tenant | `apOps.LockGL` |
| `POST` | `/api/tenant/finance/accounting-periods/reopen` | staff token + tenant | `apOps.Reopen` |
| `POST` | `/api/tenant/finance/accounting-periods/unlock-ap` | staff token + tenant | `apOps.UnlockAP` |
| `POST` | `/api/tenant/finance/accounting-periods/unlock-ar` | staff token + tenant | `apOps.UnlockAR` |
| `POST` | `/api/tenant/finance/accounting-periods/unlock-gl` | staff token + tenant | `apOps.UnlockGL` |
| `GET` | `/api/tenant/finance/accounting-periods/{uuid}` | staff token + tenant | `apOps.Get` |
| `GET` | `/api/tenant/finance/accounting-periods/{uuid}/history` | staff token + tenant | `apOps.History` |
| `GET` | `/api/tenant/finance/accounts` | staff token + tenant | `coa.List` |
| `POST` | `/api/tenant/finance/accounts` | staff token + tenant | `coa.Create` |
| `PATCH` | `/api/tenant/finance/accounts/bulk` | staff token + tenant | `coa.BulkUpdate` |
| `GET` | `/api/tenant/finance/accounts/categories` | staff token + tenant | `coa.Categories` |
| `POST` | `/api/tenant/finance/accounts/categories` | staff token + tenant | `coa.CreateCategory` |
| `PATCH` | `/api/tenant/finance/accounts/categories/{id}` | staff token + tenant | `coa.RenameCategory` |
| `POST` | `/api/tenant/finance/accounts/search` | staff token + tenant | `coa.Search` |
| `POST` | `/api/tenant/finance/accounts/subcategories` | staff token + tenant | `coa.CreateSubCategory` |
| `PATCH` | `/api/tenant/finance/accounts/subcategories/{id}` | staff token + tenant | `coa.RenameSubCategory` |
| `GET` | `/api/tenant/finance/accounts/tree` | staff token + tenant | `coa.Tree` |
| `DELETE` | `/api/tenant/finance/accounts/{uuid}` | staff token + tenant | `coa.Delete` |
| `GET` | `/api/tenant/finance/accounts/{uuid}` | staff token + tenant | `coa.Get` |
| `PATCH` | `/api/tenant/finance/accounts/{uuid}` | staff token + tenant | `coa.Update` |
| `GET` | `/api/tenant/finance/accounts/{uuid}/history` | staff token + tenant | `coa.History` |
| `GET` | `/api/tenant/finance/cash-transfers` | staff token + tenant | `ctOps.List` |
| `POST` | `/api/tenant/finance/cash-transfers` | staff token + tenant | `ctOps.Create` |
| `POST` | `/api/tenant/finance/cash-transfers/search` | staff token + tenant | `ctOps.Search` |
| `DELETE` | `/api/tenant/finance/cash-transfers/{uuid}` | staff token + tenant | `ctOps.Delete` |
| `GET` | `/api/tenant/finance/cash-transfers/{uuid}` | staff token + tenant | `ctOps.Get` |
| `PATCH` | `/api/tenant/finance/cash-transfers/{uuid}` | staff token + tenant | `ctOps.Update` |
| `GET` | `/api/tenant/finance/cash-transfers/{uuid}/audit` | staff token + tenant | `ctOps.Audit` |
| `POST` | `/api/tenant/finance/cash-transfers/{uuid}/post` | staff token + tenant | `ctOps.Post` |
| `POST` | `/api/tenant/finance/cash-transfers/{uuid}/reverse` | staff token + tenant | `ctOps.Reverse` |
| `POST` | `/api/tenant/finance/cash-transfers/{uuid}/transition` | staff token + tenant | `ctOps.Transition` |
| `GET` | `/api/tenant/finance/fiscal-years` | staff token + tenant | `apOps.FiscalYears` |
| `POST` | `/api/tenant/finance/fiscal-years` | staff token + tenant | `apOps.GenerateYear` |

### import

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/import/jobs` | staff token + tenant | `importOps.ListJobs` |
| `POST` | `/api/tenant/import/jobs` | staff token + tenant | `importOps.CreateJob` |
| `GET` | `/api/tenant/import/jobs/{jobId}` | staff token + tenant | `importOps.GetJob` |
| `POST` | `/api/tenant/import/jobs/{jobId}/commit` | staff token + tenant | `importOps.Commit` |
| `GET` | `/api/tenant/import/jobs/{jobId}/rows` | staff token + tenant | `importOps.ListRows` |
| `PATCH` | `/api/tenant/import/jobs/{jobId}/rows/{rowId}` | staff token + tenant | `importOps.UpdateRow` |
| `POST` | `/api/tenant/import/presign` | staff token + tenant | `importOps.Presign` |

### install-appointments

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/install-appointments` | staff token + tenant | `installSched.Feed` |
| `POST` | `/api/tenant/install-appointments` | staff token + tenant | `installSched.Create` |
| `GET` | `/api/tenant/install-appointments/crew-options` | staff token + tenant | `installSched.CrewOptions` |
| `GET` | `/api/tenant/install-appointments/{uuid}` | staff token + tenant | `installSched.Get` |
| `PATCH` | `/api/tenant/install-appointments/{uuid}` | staff token + tenant | `installSched.Update` |
| `POST` | `/api/tenant/install-appointments/{uuid}/cancel` | staff token + tenant | `installSched.Cancel` |
| `POST` | `/api/tenant/install-appointments/{uuid}/complete` | staff token + tenant | `installSched.Complete` |
| `GET` | `/api/tenant/install-appointments/{uuid}/history` | staff token + tenant | `installSched.History` |

### integrations

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/integrations/hubspot` | staff token + tenant | `hubspotOps.GetStatus` |
| `PUT` | `/api/tenant/integrations/hubspot/auto-sync` | staff token + tenant | `hubspotOps.SetAutoSync` |
| `POST` | `/api/tenant/integrations/hubspot/callback` | staff token + tenant | `hubspotOps.Callback` |
| `POST` | `/api/tenant/integrations/hubspot/check` | staff token + tenant | `hubspotOps.Check` |
| `POST` | `/api/tenant/integrations/hubspot/connect` | staff token + tenant | `hubspotOps.Connect` |
| `POST` | `/api/tenant/integrations/hubspot/disconnect` | staff token + tenant | `hubspotOps.Disconnect` |
| `GET` | `/api/tenant/integrations/hubspot/log` | staff token + tenant | `hubspotOps.Log` |
| `GET` | `/api/tenant/integrations/hubspot/record-status` | staff token + tenant | `hubspotOps.RecordStatus` |
| `POST` | `/api/tenant/integrations/hubspot/sync` | staff token + tenant | `hubspotOps.Sync` |
| `POST` | `/api/tenant/integrations/hubspot/sync/record` | staff token + tenant | `hubspotOps.SyncRecord` |
| `GET` | `/api/tenant/integrations/payment-links` | staff token + tenant | `payLinkSettingOps.Get` |
| `PUT` | `/api/tenant/integrations/payment-links` | staff token + tenant | `payLinkSettingOps.Set` |
| `GET` | `/api/tenant/integrations/quickbooks` | staff token + tenant | `qboOps.GetStatus` |
| `GET` | `/api/tenant/integrations/quickbooks/accounts` | staff token + tenant | `qboOps.MatchedAccounts` |
| `PUT` | `/api/tenant/integrations/quickbooks/auto-sync` | staff token + tenant | `qboOps.SetAutoSync` |
| `POST` | `/api/tenant/integrations/quickbooks/callback` | staff token + tenant | `qboOps.Callback` |
| `POST` | `/api/tenant/integrations/quickbooks/check` | staff token + tenant | `qboOps.Check` |
| `POST` | `/api/tenant/integrations/quickbooks/connect` | staff token + tenant | `qboOps.Connect` |
| `POST` | `/api/tenant/integrations/quickbooks/disconnect` | staff token + tenant | `qboOps.Disconnect` |
| `GET` | `/api/tenant/integrations/quickbooks/record-status` | staff token + tenant | `qboOps.RecordStatus` |
| `GET` | `/api/tenant/integrations/quickbooks/sync-log` | staff token + tenant | `qboOps.SyncLog` |
| `POST` | `/api/tenant/integrations/quickbooks/sync-log/clear` | staff token + tenant | `qboOps.ClearAttention` |
| `POST` | `/api/tenant/integrations/quickbooks/sync/credit-memos` | staff token + tenant | `qboOps.SyncCreditMemos` |
| `POST` | `/api/tenant/integrations/quickbooks/sync/customers` | staff token + tenant | `qboOps.SyncCustomers` |
| `POST` | `/api/tenant/integrations/quickbooks/sync/invoices` | staff token + tenant | `qboOps.SyncInvoices` |
| `POST` | `/api/tenant/integrations/quickbooks/sync/items` | staff token + tenant | `qboOps.SyncItems` |
| `POST` | `/api/tenant/integrations/quickbooks/sync/payments` | staff token + tenant | `qboOps.SyncPayments` |
| `POST` | `/api/tenant/integrations/quickbooks/sync/record` | staff token + tenant | `qboOps.SyncRecord` |
| `POST` | `/api/tenant/integrations/quickbooks/sync/refunds` | staff token + tenant | `qboOps.SyncRefunds` |
| `GET` | `/api/tenant/integrations/ramp` | staff token + tenant | `rampOps.GetStatus` |
| `PUT` | `/api/tenant/integrations/ramp/auto-sync` | staff token + tenant | `rampOps.SetAutoSync` |
| `POST` | `/api/tenant/integrations/ramp/callback` | staff token + tenant | `rampOps.Callback` |
| `POST` | `/api/tenant/integrations/ramp/check` | staff token + tenant | `rampOps.Check` |
| `POST` | `/api/tenant/integrations/ramp/connect` | staff token + tenant | `rampOps.Connect` |
| `POST` | `/api/tenant/integrations/ramp/disconnect` | staff token + tenant | `rampOps.Disconnect` |
| `GET` | `/api/tenant/integrations/ramp/log` | staff token + tenant | `rampOps.Log` |
| `POST` | `/api/tenant/integrations/ramp/pull` | staff token + tenant | `rampOps.Pull` |
| `GET` | `/api/tenant/integrations/ramp/record-status` | staff token + tenant | `rampOps.RecordStatus` |
| `POST` | `/api/tenant/integrations/ramp/sync` | staff token + tenant | `rampOps.Sync` |
| `POST` | `/api/tenant/integrations/ramp/sync/record` | staff token + tenant | `rampOps.SyncRecord` |
| `PUT` | `/api/tenant/integrations/ramp/vendor-owner` | staff token + tenant | `rampOps.SetVendorOwner` |
| `GET` | `/api/tenant/integrations/ramp/vendor-owners` | staff token + tenant | `rampOps.VendorOwners` |
| `POST` | `/api/tenant/integrations/ramp/webhook` | staff token + tenant | `rampOps.SetUpWebhook` |
| `GET` | `/api/tenant/integrations/salesforce` | staff token + tenant | `salesforceOps.GetStatus` |
| `PUT` | `/api/tenant/integrations/salesforce/auto-sync` | staff token + tenant | `salesforceOps.SetAutoSync` |
| `POST` | `/api/tenant/integrations/salesforce/callback` | staff token + tenant | `salesforceOps.Callback` |
| `POST` | `/api/tenant/integrations/salesforce/check` | staff token + tenant | `salesforceOps.Check` |
| `POST` | `/api/tenant/integrations/salesforce/connect` | staff token + tenant | `salesforceOps.Connect` |
| `POST` | `/api/tenant/integrations/salesforce/disconnect` | staff token + tenant | `salesforceOps.Disconnect` |
| `GET` | `/api/tenant/integrations/salesforce/log` | staff token + tenant | `salesforceOps.Log` |
| `POST` | `/api/tenant/integrations/salesforce/pull` | staff token + tenant | `salesforceOps.Pull` |
| `GET` | `/api/tenant/integrations/salesforce/record-status` | staff token + tenant | `salesforceOps.RecordStatus` |
| `POST` | `/api/tenant/integrations/salesforce/sync` | staff token + tenant | `salesforceOps.Sync` |
| `POST` | `/api/tenant/integrations/salesforce/sync/record` | staff token + tenant | `salesforceOps.SyncRecord` |
| `GET` | `/api/tenant/integrations/square` | staff token + tenant | `squareOps.GetStatus` |
| `POST` | `/api/tenant/integrations/square` | staff token + tenant | `squareOps.Connect` |
| `POST` | `/api/tenant/integrations/square/check` | staff token + tenant | `squareOps.Check` |
| `POST` | `/api/tenant/integrations/square/disconnect` | staff token + tenant | `squareOps.Disconnect` |
| `PUT` | `/api/tenant/integrations/square/location` | staff token + tenant | `squareOps.SetLocation` |
| `GET` | `/api/tenant/integrations/square/locations` | staff token + tenant | `squareOps.Locations` |
| `GET` | `/api/tenant/integrations/stripe` | staff token + tenant | `stripeOps.GetStatus` |
| `POST` | `/api/tenant/integrations/stripe` | staff token + tenant | `stripeOps.Connect` |
| `POST` | `/api/tenant/integrations/stripe/check` | staff token + tenant | `stripeOps.Check` |
| `POST` | `/api/tenant/integrations/stripe/disconnect` | staff token + tenant | `stripeOps.Disconnect` |
| `GET` | `/api/tenant/integrations/sync-rules` | staff token + tenant | `integrationRuleOps.List` |
| `PUT` | `/api/tenant/integrations/sync-rules` | staff token + tenant | `integrationRuleOps.Set` |

### inventory

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/inventory/adjustments` | staff token + tenant | `invAdj.List` |
| `POST` | `/api/tenant/inventory/adjustments` | staff token + tenant | `invAdj.Create` |
| `POST` | `/api/tenant/inventory/adjustments/search` | staff token + tenant | `invAdj.Search` |
| `DELETE` | `/api/tenant/inventory/adjustments/{uuid}` | staff token + tenant | `invAdj.Delete` |
| `GET` | `/api/tenant/inventory/adjustments/{uuid}` | staff token + tenant | `invAdj.Get` |
| `PATCH` | `/api/tenant/inventory/adjustments/{uuid}` | staff token + tenant | `invAdj.Update` |
| `GET` | `/api/tenant/inventory/adjustments/{uuid}/history` | staff token + tenant | `invAdj.History` |
| `POST` | `/api/tenant/inventory/adjustments/{uuid}/post` | staff token + tenant | `invAdj.Post` |
| `POST` | `/api/tenant/inventory/adjustments/{uuid}/transition` | staff token + tenant | `invAdj.Transition` |
| `GET` | `/api/tenant/inventory/bin-transfers` | staff token + tenant | `invBinTrf.List` |
| `POST` | `/api/tenant/inventory/bin-transfers` | staff token + tenant | `invBinTrf.Create` |
| `POST` | `/api/tenant/inventory/bin-transfers/search` | staff token + tenant | `invBinTrf.Search` |
| `DELETE` | `/api/tenant/inventory/bin-transfers/{uuid}` | staff token + tenant | `invBinTrf.Delete` |
| `GET` | `/api/tenant/inventory/bin-transfers/{uuid}` | staff token + tenant | `invBinTrf.Get` |
| `PATCH` | `/api/tenant/inventory/bin-transfers/{uuid}` | staff token + tenant | `invBinTrf.Update` |
| `POST` | `/api/tenant/inventory/bin-transfers/{uuid}/approve` | staff token + tenant | `invBinTrf.Approve` |
| `POST` | `/api/tenant/inventory/bin-transfers/{uuid}/complete` | staff token + tenant | `invBinTrf.Complete` |
| `GET` | `/api/tenant/inventory/bin-transfers/{uuid}/history` | staff token + tenant | `invBinTrf.History` |
| `POST` | `/api/tenant/inventory/bin-transfers/{uuid}/reject` | staff token + tenant | `invBinTrf.Reject` |
| `POST` | `/api/tenant/inventory/bin-transfers/{uuid}/transition` | staff token + tenant | `invBinTrf.Transition` |
| `GET` | `/api/tenant/inventory/bins` | staff token + tenant | `invBin.List` |
| `POST` | `/api/tenant/inventory/bins` | staff token + tenant | `invBin.Create` |
| `GET` | `/api/tenant/inventory/bins/tree` | staff token + tenant | `invBin.Tree` |
| `DELETE` | `/api/tenant/inventory/bins/{uuid}` | staff token + tenant | `invBin.Delete` |
| `GET` | `/api/tenant/inventory/bins/{uuid}` | staff token + tenant | `invBin.Get` |
| `PATCH` | `/api/tenant/inventory/bins/{uuid}` | staff token + tenant | `invBin.Update` |
| `GET` | `/api/tenant/inventory/bins/{uuid}/history` | staff token + tenant | `invBin.History` |
| `GET` | `/api/tenant/inventory/bundles` | staff token + tenant | `invBundle.List` |
| `POST` | `/api/tenant/inventory/bundles` | staff token + tenant | `invBundle.Create` |
| `DELETE` | `/api/tenant/inventory/bundles/{uuid}` | staff token + tenant | `invBundle.Delete` |
| `GET` | `/api/tenant/inventory/bundles/{uuid}` | staff token + tenant | `invBundle.Get` |
| `PATCH` | `/api/tenant/inventory/bundles/{uuid}` | staff token + tenant | `invBundle.Update` |
| `PATCH` | `/api/tenant/inventory/bundles/{uuid}/bin` | staff token + tenant | `invBundle.MoveBin` |
| `POST` | `/api/tenant/inventory/bundles/{uuid}/break` | staff token + tenant | `invBundle.Break` |
| `DELETE` | `/api/tenant/inventory/bundles/{uuid}/members` | staff token + tenant | `invBundle.RemoveMembers` |
| `GET` | `/api/tenant/inventory/bundles/{uuid}/members` | staff token + tenant | `invBundle.Members` |
| `POST` | `/api/tenant/inventory/bundles/{uuid}/members` | staff token + tenant | `invBundle.AddMembers` |
| `POST` | `/api/tenant/inventory/bundles/{uuid}/seal` | staff token + tenant | `invBundle.Seal` |
| `GET` | `/api/tenant/inventory/counts` | staff token + tenant | `invCnt.List` |
| `POST` | `/api/tenant/inventory/counts` | staff token + tenant | `invCnt.Create` |
| `POST` | `/api/tenant/inventory/counts/search` | staff token + tenant | `invCnt.Search` |
| `DELETE` | `/api/tenant/inventory/counts/{uuid}` | staff token + tenant | `invCnt.Delete` |
| `GET` | `/api/tenant/inventory/counts/{uuid}` | staff token + tenant | `invCnt.Get` |
| `PATCH` | `/api/tenant/inventory/counts/{uuid}` | staff token + tenant | `invCnt.Update` |
| `POST` | `/api/tenant/inventory/counts/{uuid}/counts` | staff token + tenant | `invCnt.RecordCounts` |
| `POST` | `/api/tenant/inventory/counts/{uuid}/freeze` | staff token + tenant | `invCnt.Freeze` |
| `GET` | `/api/tenant/inventory/counts/{uuid}/history` | staff token + tenant | `invCnt.History` |
| `POST` | `/api/tenant/inventory/counts/{uuid}/post` | staff token + tenant | `invCnt.Post` |
| `POST` | `/api/tenant/inventory/counts/{uuid}/transition` | staff token + tenant | `invCnt.Transition` |
| `POST` | `/api/tenant/inventory/counts/{uuid}/unexpected` | staff token + tenant | `invCnt.AddUnexpected` |
| `GET` | `/api/tenant/inventory/items` | staff token + tenant | `inv.List` |
| `POST` | `/api/tenant/inventory/items` | staff token + tenant | `inv.Create` |
| `POST` | `/api/tenant/inventory/items/search` | staff token + tenant | `inv.Search` |
| `DELETE` | `/api/tenant/inventory/items/{uuid}` | staff token + tenant | `inv.Delete` |
| `GET` | `/api/tenant/inventory/items/{uuid}` | staff token + tenant | `inv.Get` |
| `PATCH` | `/api/tenant/inventory/items/{uuid}` | staff token + tenant | `inv.Update` |
| `GET` | `/api/tenant/inventory/items/{uuid}/history` | staff token + tenant | `inv.History` |
| `GET` | `/api/tenant/inventory/items/{uuid}/stock` | staff token + tenant | `inv.StockForItem` |
| `GET` | `/api/tenant/inventory/kits` | staff token + tenant | `inv.ListKits` |
| `POST` | `/api/tenant/inventory/kits` | staff token + tenant | `inv.CreateKit` |
| `POST` | `/api/tenant/inventory/kits/search` | staff token + tenant | `inv.SearchKits` |
| `DELETE` | `/api/tenant/inventory/kits/{uuid}` | staff token + tenant | `inv.DeleteKit` |
| `GET` | `/api/tenant/inventory/kits/{uuid}` | staff token + tenant | `inv.GetKit` |
| `PATCH` | `/api/tenant/inventory/kits/{uuid}` | staff token + tenant | `inv.UpdateKit` |
| `GET` | `/api/tenant/inventory/lookups` | staff token + tenant | `invLookup.All` |
| `GET` | `/api/tenant/inventory/lookups/{kind}` | staff token + tenant | `invLookup.List` |
| `POST` | `/api/tenant/inventory/lookups/{kind}` | staff token + tenant | `invLookup.Create` |
| `DELETE` | `/api/tenant/inventory/lookups/{kind}/{id}` | staff token + tenant | `invLookup.Delete` |
| `PATCH` | `/api/tenant/inventory/lookups/{kind}/{id}` | staff token + tenant | `invLookup.Update` |
| `GET` | `/api/tenant/inventory/slabs/{uuid}` | staff token + tenant | `invUnit.Get` |
| `POST` | `/api/tenant/inventory/slabs/{uuid}/scrap` | staff token + tenant | `invUnit.Scrap` |
| `PATCH` | `/api/tenant/inventory/stock/reorder-point` | staff token + tenant | `inv.SetReorderPoint` |
| `POST` | `/api/tenant/inventory/stock/totals` | staff token + tenant | `inv.StockTotals` |
| `GET` | `/api/tenant/inventory/transfers` | staff token + tenant | `invTrf.List` |
| `POST` | `/api/tenant/inventory/transfers` | staff token + tenant | `invTrf.Create` |
| `GET` | `/api/tenant/inventory/transfers/in-transit` | staff token + tenant | `invTrf.InTransit` |
| `POST` | `/api/tenant/inventory/transfers/search` | staff token + tenant | `invTrf.Search` |
| `DELETE` | `/api/tenant/inventory/transfers/{uuid}` | staff token + tenant | `invTrf.Delete` |
| `GET` | `/api/tenant/inventory/transfers/{uuid}` | staff token + tenant | `invTrf.Get` |
| `PATCH` | `/api/tenant/inventory/transfers/{uuid}` | staff token + tenant | `invTrf.Update` |
| `GET` | `/api/tenant/inventory/transfers/{uuid}/history` | staff token + tenant | `invTrf.History` |
| `POST` | `/api/tenant/inventory/transfers/{uuid}/receive` | staff token + tenant | `invTrf.Receive` |
| `POST` | `/api/tenant/inventory/transfers/{uuid}/ship` | staff token + tenant | `invTrf.Ship` |
| `POST` | `/api/tenant/inventory/transfers/{uuid}/transition` | staff token + tenant | `invTrf.Transition` |
| `GET` | `/api/tenant/inventory/units` | staff token + tenant | `invUnit.List` |
| `GET` | `/api/tenant/inventory/units/remnants` | staff token + tenant | `invUnit.Remnants` |
| `POST` | `/api/tenant/inventory/units/search` | staff token + tenant | `invUnit.Search` |
| `POST` | `/api/tenant/inventory/units/summary` | staff token + tenant | `invUnit.Summary` |
| `GET` | `/api/tenant/inventory/units/{uuid}` | staff token + tenant | `invUnit.Get` |
| `PATCH` | `/api/tenant/inventory/units/{uuid}/bin` | staff token + tenant | `invUnit.MoveBin` |
| `POST` | `/api/tenant/inventory/units/{uuid}/cut` | staff token + tenant | `invUnit.Cut` |
| `GET` | `/api/tenant/inventory/units/{uuid}/history` | staff token + tenant | `invUnit.History` |
| `POST` | `/api/tenant/inventory/units/{uuid}/inspection` | staff token + tenant | `invUnit.Inspect` |
| `DELETE` | `/api/tenant/inventory/units/{uuid}/photo` | staff token + tenant | `invUnitPhoto.Delete` |
| `GET` | `/api/tenant/inventory/units/{uuid}/photo` | staff token + tenant | `invUnitPhoto.Get` |
| `PUT` | `/api/tenant/inventory/units/{uuid}/photo` | staff token + tenant | `invUnitPhoto.Upload` |
| `POST` | `/api/tenant/inventory/units/{uuid}/release` | staff token + tenant | `invUnit.ReleaseReservation` |
| `POST` | `/api/tenant/inventory/units/{uuid}/reserve` | staff token + tenant | `invUnit.Reserve` |
| `POST` | `/api/tenant/inventory/units/{uuid}/scrap` | staff token + tenant | `invUnit.Scrap` |
| `GET` | `/api/tenant/inventory/warehouses` | staff token + tenant | `invWh.List` |
| `GET` | `/api/tenant/inventory/warehouses/{uuid}` | staff token + tenant | `invWh.Get` |

### invites

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/invites` | staff token + tenant | `userOps.ListInvites` |
| `DELETE` | `/api/tenant/invites/{id}` | staff token + tenant | `userOps.RevokeInvite` |
| `POST` | `/api/tenant/invites/{id}/resend` | staff token + tenant | `userOps.ResendInvite` |

### invoices

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/invoices` | staff token + tenant | `invOps.List` |
| `POST` | `/api/tenant/invoices` | staff token + tenant | `invOps.Create` |
| `POST` | `/api/tenant/invoices/search` | staff token + tenant | `invOps.Search` |
| `DELETE` | `/api/tenant/invoices/{uuid}` | staff token + tenant | `invOps.Delete` |
| `GET` | `/api/tenant/invoices/{uuid}` | staff token + tenant | `invOps.Get` |
| `PATCH` | `/api/tenant/invoices/{uuid}` | staff token + tenant | `invOps.Update` |
| `POST` | `/api/tenant/invoices/{uuid}/approve` | staff token + tenant | `invOps.Approve` |
| `GET` | `/api/tenant/invoices/{uuid}/audit` | staff token + tenant | `invOps.Audit` |
| `GET` | `/api/tenant/invoices/{uuid}/credit-memos` | staff token + tenant | `invOps.CreditMemos` |
| `GET` | `/api/tenant/invoices/{uuid}/pay-link` | staff token + tenant | `invOps.PayLink` |
| `POST` | `/api/tenant/invoices/{uuid}/pay-link` | staff token + tenant | `invOps.CreatePayLink` |
| `POST` | `/api/tenant/invoices/{uuid}/payment` | staff token + tenant | `invOps.RecordPayment` |
| `GET` | `/api/tenant/invoices/{uuid}/payments` | staff token + tenant | `invOps.Payments` |
| `ANY` | `/api/tenant/invoices/{uuid}/portal-messages` | staff token + tenant | `portalMessageOps.MessagesFor` |
| `POST` | `/api/tenant/invoices/{uuid}/reject` | staff token + tenant | `invOps.Reject` |
| `POST` | `/api/tenant/invoices/{uuid}/transition` | staff token + tenant | `invOps.Transition` |

### item-receipts

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/item-receipts` | staff token + tenant | `irOps.List` |
| `POST` | `/api/tenant/item-receipts` | staff token + tenant | `irOps.Create` |
| `POST` | `/api/tenant/item-receipts/search` | staff token + tenant | `irOps.Search` |
| `DELETE` | `/api/tenant/item-receipts/{uuid}` | staff token + tenant | `irOps.Delete` |
| `GET` | `/api/tenant/item-receipts/{uuid}` | staff token + tenant | `irOps.Get` |
| `PATCH` | `/api/tenant/item-receipts/{uuid}` | staff token + tenant | `irOps.Update` |
| `GET` | `/api/tenant/item-receipts/{uuid}/audit` | staff token + tenant | `irOps.Audit` |
| `POST` | `/api/tenant/item-receipts/{uuid}/post` | staff token + tenant | `irOps.Post` |
| `POST` | `/api/tenant/item-receipts/{uuid}/transition` | staff token + tenant | `irOps.Transition` |
| `POST` | `/api/tenant/item-receipts/{uuid}/void` | staff token + tenant | `irOps.Void` |

### me

| Method | Path | Requires | Handler |
|---|---|---|---|
| `ANY` | `/api/tenant/me` | staff token + tenant | `` |

### my-transactions

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/my-transactions` | staff token + tenant | `myTxOps.List` |
| `GET` | `/api/tenant/my-transactions/summary` | staff token + tenant | `myTxOps.Overview` |

### payments

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/payments` | staff token + tenant | `payOps.List` |
| `POST` | `/api/tenant/payments` | staff token + tenant | `payOps.Create` |
| `POST` | `/api/tenant/payments/search` | staff token + tenant | `payOps.Search` |
| `DELETE` | `/api/tenant/payments/{uuid}` | staff token + tenant | `payOps.Delete` |
| `GET` | `/api/tenant/payments/{uuid}` | staff token + tenant | `payOps.Get` |
| `PATCH` | `/api/tenant/payments/{uuid}` | staff token + tenant | `payOps.Update` |
| `POST` | `/api/tenant/payments/{uuid}/apply` | staff token + tenant | `payOps.Apply` |
| `POST` | `/api/tenant/payments/{uuid}/approve` | staff token + tenant | `payOps.Approve` |
| `GET` | `/api/tenant/payments/{uuid}/audit` | staff token + tenant | `payOps.Audit` |
| `ANY` | `/api/tenant/payments/{uuid}/portal-messages` | staff token + tenant | `portalMessageOps.MessagesFor` |
| `GET` | `/api/tenant/payments/{uuid}/refunds` | staff token + tenant | `payOps.Refunds` |
| `POST` | `/api/tenant/payments/{uuid}/reject` | staff token + tenant | `payOps.Reject` |
| `POST` | `/api/tenant/payments/{uuid}/transition` | staff token + tenant | `payOps.Transition` |
| `POST` | `/api/tenant/payments/{uuid}/unapply` | staff token + tenant | `payOps.Unapply` |

### permissions

| Method | Path | Requires | Handler |
|---|---|---|---|
| `ANY` | `/api/tenant/permissions/catalog` | staff token + tenant | `rbac.Catalog` |

### portal-users

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/portal-users` | staff token + tenant | `portalAccessOps.ListAllPortalUsers` |

### purchase-orders

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/purchase-orders` | staff token + tenant | `poOps.List` |
| `POST` | `/api/tenant/purchase-orders` | staff token + tenant | `poOps.Create` |
| `POST` | `/api/tenant/purchase-orders/search` | staff token + tenant | `poOps.Search` |
| `DELETE` | `/api/tenant/purchase-orders/{uuid}` | staff token + tenant | `poOps.Delete` |
| `GET` | `/api/tenant/purchase-orders/{uuid}` | staff token + tenant | `poOps.Get` |
| `PATCH` | `/api/tenant/purchase-orders/{uuid}` | staff token + tenant | `poOps.Update` |
| `POST` | `/api/tenant/purchase-orders/{uuid}/approve` | staff token + tenant | `poOps.Approve` |
| `GET` | `/api/tenant/purchase-orders/{uuid}/audit` | staff token + tenant | `poOps.Audit` |
| `POST` | `/api/tenant/purchase-orders/{uuid}/convert-to-bill` | staff token + tenant | `poOps.ConvertToBill` |
| `GET` | `/api/tenant/purchase-orders/{uuid}/next-slab-serial` | staff token + tenant | `irOps.NextSlabSequence` |
| `GET` | `/api/tenant/purchase-orders/{uuid}/on-order-slabs` | staff token + tenant | `irOps.OnOrderSlabs` |
| `GET` | `/api/tenant/purchase-orders/{uuid}/receipts` | staff token + tenant | `irOps.ForPurchaseOrder` |
| `POST` | `/api/tenant/purchase-orders/{uuid}/reject` | staff token + tenant | `poOps.Reject` |
| `POST` | `/api/tenant/purchase-orders/{uuid}/resend` | staff token + tenant | `poOps.ResendToVendor` |
| `POST` | `/api/tenant/purchase-orders/{uuid}/transition` | staff token + tenant | `poOps.Transition` |

### quotes

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/quotes` | staff token + tenant | `quo.List` |
| `POST` | `/api/tenant/quotes` | staff token + tenant | `quo.Create` |
| `POST` | `/api/tenant/quotes/search` | staff token + tenant | `quo.Search` |
| `DELETE` | `/api/tenant/quotes/{uuid}` | staff token + tenant | `quo.Delete` |
| `GET` | `/api/tenant/quotes/{uuid}` | staff token + tenant | `quo.Get` |
| `PATCH` | `/api/tenant/quotes/{uuid}` | staff token + tenant | `quo.Update` |
| `POST` | `/api/tenant/quotes/{uuid}/approve` | staff token + tenant | `quo.Approve` |
| `GET` | `/api/tenant/quotes/{uuid}/audit` | staff token + tenant | `quo.Audit` |
| `POST` | `/api/tenant/quotes/{uuid}/convert` | staff token + tenant | `quo.Convert` |
| `POST` | `/api/tenant/quotes/{uuid}/reject` | staff token + tenant | `quo.Reject` |
| `POST` | `/api/tenant/quotes/{uuid}/transition` | staff token + tenant | `quo.Transition` |

### records

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/records/approvals/pending` | staff token + tenant | `wf.PendingApprovalsQueue` |
| `GET` | `/api/tenant/records/{id}` | staff token + tenant | `wf.GetRecord` |
| `PATCH` | `/api/tenant/records/{id}` | staff token + tenant | `wf.UpdateRecord` |
| `POST` | `/api/tenant/records/{id}/approve` | staff token + tenant | `wf.ApproveRecord` |
| `GET` | `/api/tenant/records/{id}/attachments` | staff token + tenant | `attachOps.ListAttachments` |
| `POST` | `/api/tenant/records/{id}/attachments` | staff token + tenant | `attachOps.ConfirmAttachments` |
| `POST` | `/api/tenant/records/{id}/attachments/presign-batch` | staff token + tenant | `attachOps.PresignBatch` |
| `DELETE` | `/api/tenant/records/{id}/attachments/{attachmentId}` | staff token + tenant | `attachOps.DeleteAttachment` |
| `GET` | `/api/tenant/records/{id}/attachments/{attachmentId}/download` | staff token + tenant | `attachOps.DownloadAttachment` |
| `GET` | `/api/tenant/records/{id}/document/pdf` | staff token + tenant | `docOps.GetPDF` |
| `POST` | `/api/tenant/records/{id}/document/send` | staff token + tenant | `docOps.Send` |
| `GET` | `/api/tenant/records/{id}/document/sends` | staff token + tenant | `docOps.Sends` |
| `GET` | `/api/tenant/records/{id}/emails` | staff token + tenant | `recordEmailOps.List` |
| `POST` | `/api/tenant/records/{id}/emails` | staff token + tenant | `recordEmailOps.Reply` |
| `GET` | `/api/tenant/records/{id}/emails/attachments/{attachmentId}/download` | staff token + tenant | `recordEmailOps.DownloadAttachment` |
| `POST` | `/api/tenant/records/{id}/transition` | staff token + tenant | `wf.TransitionRecord` |

### refunds

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/refunds` | staff token + tenant | `rfndOps.List` |
| `POST` | `/api/tenant/refunds` | staff token + tenant | `rfndOps.Create` |
| `POST` | `/api/tenant/refunds/search` | staff token + tenant | `rfndOps.Search` |
| `DELETE` | `/api/tenant/refunds/{uuid}` | staff token + tenant | `rfndOps.Delete` |
| `GET` | `/api/tenant/refunds/{uuid}` | staff token + tenant | `rfndOps.Get` |
| `PATCH` | `/api/tenant/refunds/{uuid}` | staff token + tenant | `rfndOps.Update` |
| `POST` | `/api/tenant/refunds/{uuid}/apply` | staff token + tenant | `rfndOps.Apply` |
| `POST` | `/api/tenant/refunds/{uuid}/approve` | staff token + tenant | `rfndOps.Approve` |
| `GET` | `/api/tenant/refunds/{uuid}/audit` | staff token + tenant | `rfndOps.Audit` |
| `ANY` | `/api/tenant/refunds/{uuid}/portal-messages` | staff token + tenant | `portalMessageOps.MessagesFor` |
| `POST` | `/api/tenant/refunds/{uuid}/reject` | staff token + tenant | `rfndOps.Reject` |
| `POST` | `/api/tenant/refunds/{uuid}/transition` | staff token + tenant | `rfndOps.Transition` |
| `POST` | `/api/tenant/refunds/{uuid}/unapply` | staff token + tenant | `rfndOps.Unapply` |

### replenishment

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/replenishment` | staff token + tenant | `replenishmentOps.List` |
| `POST` | `/api/tenant/replenishment/draft` | staff token + tenant | `replenishmentOps.Draft` |

### reports

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/reports/calendar/lead-time` | staff token + tenant | `reportsOps.OrderToInstallLeadTime` |
| `GET` | `/api/tenant/reports/calendar/on-time` | staff token + tenant | `reportsOps.OnTimeCompletion` |
| `GET` | `/api/tenant/reports/calendar/overdue` | staff token + tenant | `reportsOps.OverdueActivities` |
| `GET` | `/api/tenant/reports/calendar/upcoming-installs` | staff token + tenant | `reportsOps.UpcomingInstalls` |
| `GET` | `/api/tenant/reports/crm/funnel` | staff token + tenant | `reportsOps.ConversionFunnel` |
| `GET` | `/api/tenant/reports/crm/lead-sources` | staff token + tenant | `reportsOps.LeadSources` |
| `GET` | `/api/tenant/reports/crm/stale` | staff token + tenant | `reportsOps.StaleRecords` |
| `GET` | `/api/tenant/reports/custom` | staff token + tenant | `reportsOps.CustomList` |
| `POST` | `/api/tenant/reports/custom` | staff token + tenant | `reportsOps.CustomCreate` |
| `GET` | `/api/tenant/reports/custom/catalog` | staff token + tenant | `reportsOps.CustomCatalog` |
| `POST` | `/api/tenant/reports/custom/interpret` | staff token + tenant | `aiOps.InterpretCustomReport` |
| `POST` | `/api/tenant/reports/custom/run` | staff token + tenant | `reportsOps.CustomRun` |
| `DELETE` | `/api/tenant/reports/custom/{uuid}` | staff token + tenant | `reportsOps.CustomDelete` |
| `GET` | `/api/tenant/reports/custom/{uuid}` | staff token + tenant | `reportsOps.CustomGet` |
| `PUT` | `/api/tenant/reports/custom/{uuid}` | staff token + tenant | `reportsOps.CustomUpdate` |
| `POST` | `/api/tenant/reports/custom/{uuid}/copy` | staff token + tenant | `reportsOps.CustomCopy` |
| `GET` | `/api/tenant/reports/finance/account-lines` | staff token + tenant | `reportsOps.AccountLines` |
| `GET` | `/api/tenant/reports/finance/profit-loss` | staff token + tenant | `reportsOps.ProfitAndLoss` |
| `GET` | `/api/tenant/reports/inventory/low-stock` | staff token + tenant | `reportsOps.LowStock` |
| `GET` | `/api/tenant/reports/inventory/movement` | staff token + tenant | `reportsOps.StockMovement` |
| `GET` | `/api/tenant/reports/inventory/slabs` | staff token + tenant | `reportsOps.SlabAvailability` |
| `GET` | `/api/tenant/reports/inventory/stock` | staff token + tenant | `reportsOps.StockOnHand` |
| `GET` | `/api/tenant/reports/purchases/ap-aging` | staff token + tenant | `reportsOps.APAging` |
| `GET` | `/api/tenant/reports/purchases/by-item` | staff token + tenant | `reportsOps.PurchasesByItem` |
| `GET` | `/api/tenant/reports/purchases/by-vendor` | staff token + tenant | `reportsOps.PurchasesByVendor` |
| `GET` | `/api/tenant/reports/purchases/open-pos` | staff token + tenant | `reportsOps.OpenPurchaseOrders` |
| `GET` | `/api/tenant/reports/sales/by-customer` | staff token + tenant | `reportsOps.SalesByCustomer` |
| `GET` | `/api/tenant/reports/sales/by-item` | staff token + tenant | `reportsOps.SalesByItem` |
| `GET` | `/api/tenant/reports/sales/records` | staff token + tenant | `reportsOps.SalesRecords` |
| `GET` | `/api/tenant/reports/sales/trend` | staff token + tenant | `reportsOps.SalesTrend` |

### requisitions

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/requisitions` | staff token + tenant | `reqnOps.List` |
| `POST` | `/api/tenant/requisitions` | staff token + tenant | `reqnOps.Create` |
| `POST` | `/api/tenant/requisitions/search` | staff token + tenant | `reqnOps.Search` |
| `DELETE` | `/api/tenant/requisitions/{uuid}` | staff token + tenant | `reqnOps.Delete` |
| `GET` | `/api/tenant/requisitions/{uuid}` | staff token + tenant | `reqnOps.Get` |
| `PATCH` | `/api/tenant/requisitions/{uuid}` | staff token + tenant | `reqnOps.Update` |
| `POST` | `/api/tenant/requisitions/{uuid}/approve` | staff token + tenant | `reqnOps.Approve` |
| `GET` | `/api/tenant/requisitions/{uuid}/audit` | staff token + tenant | `reqnOps.Audit` |
| `POST` | `/api/tenant/requisitions/{uuid}/convert` | staff token + tenant | `reqnOps.Convert` |
| `POST` | `/api/tenant/requisitions/{uuid}/reject` | staff token + tenant | `reqnOps.Reject` |
| `POST` | `/api/tenant/requisitions/{uuid}/transition` | staff token + tenant | `reqnOps.Transition` |

### roles

| Method | Path | Requires | Handler |
|---|---|---|---|
| `ANY` | `/api/tenant/roles` | staff token + tenant | `rbac.Roles` |
| `ANY` | `/api/tenant/roles/` | staff token + tenant | `rbac.Role` |

### sales-orders

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/sales-orders` | staff token + tenant | `so.List` |
| `POST` | `/api/tenant/sales-orders` | staff token + tenant | `so.Create` |
| `GET` | `/api/tenant/sales-orders/schedule` | staff token + tenant | `so.ScheduleFeed` |
| `POST` | `/api/tenant/sales-orders/search` | staff token + tenant | `so.Search` |
| `DELETE` | `/api/tenant/sales-orders/{uuid}` | staff token + tenant | `so.Delete` |
| `GET` | `/api/tenant/sales-orders/{uuid}` | staff token + tenant | `so.Get` |
| `PATCH` | `/api/tenant/sales-orders/{uuid}` | staff token + tenant | `so.Update` |
| `POST` | `/api/tenant/sales-orders/{uuid}/approve` | staff token + tenant | `so.Approve` |
| `GET` | `/api/tenant/sales-orders/{uuid}/audit` | staff token + tenant | `so.Audit` |
| `POST` | `/api/tenant/sales-orders/{uuid}/convert` | staff token + tenant | `so.Convert` |
| `GET` | `/api/tenant/sales-orders/{uuid}/customer-order-form` | staff token + tenant | `so.CustomerOrderForm` |
| `PUT` | `/api/tenant/sales-orders/{uuid}/customer-order-form` | staff token + tenant | `so.UpdateCustomerOrderForm` |
| `GET` | `/api/tenant/sales-orders/{uuid}/drawing` | staff token + tenant | `so.GetDrawing` |
| `PUT` | `/api/tenant/sales-orders/{uuid}/drawing` | staff token + tenant | `so.PutDrawing` |
| `GET` | `/api/tenant/sales-orders/{uuid}/drawing/slab-options` | staff token + tenant | `soDrawingSlabs.Options` |
| `POST` | `/api/tenant/sales-orders/{uuid}/drawing/slabs` | staff token + tenant | `soDrawingSlabs.Hold` |
| `DELETE` | `/api/tenant/sales-orders/{uuid}/drawing/slabs/{slabId}` | staff token + tenant | `soDrawingSlabs.Release` |
| `GET` | `/api/tenant/sales-orders/{uuid}/drawing/versions` | staff token + tenant | `so.ListDrawingVersions` |
| `GET` | `/api/tenant/sales-orders/{uuid}/drawing/versions/{version}` | staff token + tenant | `so.GetDrawingVersion` |
| `POST` | `/api/tenant/sales-orders/{uuid}/drawing/versions/{version}/restore` | staff token + tenant | `so.RestoreDrawingVersion` |
| `POST` | `/api/tenant/sales-orders/{uuid}/fabricate` | staff token + tenant | `fj.Fabricate` |
| `GET` | `/api/tenant/sales-orders/{uuid}/inventory` | staff token + tenant | `so.Inventory` |
| `ANY` | `/api/tenant/sales-orders/{uuid}/portal-messages` | staff token + tenant | `portalMessageOps.MessagesFor` |
| `POST` | `/api/tenant/sales-orders/{uuid}/reject` | staff token + tenant | `so.Reject` |
| `GET` | `/api/tenant/sales-orders/{uuid}/schedule` | staff token + tenant | `so.Schedule` |
| `PATCH` | `/api/tenant/sales-orders/{uuid}/schedule/{code}` | staff token + tenant | `so.UpdateScheduleActivity` |
| `POST` | `/api/tenant/sales-orders/{uuid}/transition` | staff token + tenant | `so.Transition` |

### search

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/search` | staff token + tenant | `gsOps.Search` |

### settings

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/settings/attached-profile-types` | staff token + tenant | `controllers.GetAttachedProfileTypes` |
| `POST` | `/api/tenant/settings/attached-profile-types` | staff token + tenant | `controllers.CreateAttachedProfileType` |
| `PUT` | `/api/tenant/settings/attached-profile-types/{id}` | staff token + tenant | `controllers.UpdateAttachedProfileType` |
| `GET` | `/api/tenant/settings/cutout-types` | staff token + tenant | `controllers.GetCutoutTypes` |
| `GET` | `/api/tenant/settings/edge-codes` | staff token + tenant | `controllers.GetEdgeCodes` |
| `GET` | `/api/tenant/settings/edge-types` | staff token + tenant | `controllers.GetEdgeTypes` |
| `POST` | `/api/tenant/settings/edge-types` | staff token + tenant | `controllers.CreateEdgeType` |
| `PUT` | `/api/tenant/settings/edge-types/{id}` | staff token + tenant | `controllers.UpdateEdgeType` |

### sso-configs

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/sso-configs` | staff token + tenant | `sso.ListConfigs` |
| `POST` | `/api/tenant/sso-configs` | staff token + tenant | `sso.CreateConfig` |
| `DELETE` | `/api/tenant/sso-configs/{id}` | staff token + tenant | `sso.DeleteConfig` |
| `GET` | `/api/tenant/sso-configs/{id}` | staff token + tenant | `sso.GetConfig` |
| `PUT` | `/api/tenant/sso-configs/{id}` | staff token + tenant | `sso.UpdateConfig` |
| `GET` | `/api/tenant/sso-configs/{id}/domains` | staff token + tenant | `sso.ListDomains` |
| `POST` | `/api/tenant/sso-configs/{id}/domains` | staff token + tenant | `sso.CreateDomain` |
| `DELETE` | `/api/tenant/sso-configs/{id}/domains/{domainId}` | staff token + tenant | `sso.DeleteDomain` |
| `POST` | `/api/tenant/sso-configs/{id}/refresh-metadata` | staff token + tenant | `sso.RefreshMetadata` |

### subscription

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/subscription/usage` | staff token + tenant | `subscriptionUsageOps.GetUsage` |

### users

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/users` | staff token + tenant | `userOps.ListUsers` |
| `ANY` | `/api/tenant/users/` | staff token + tenant | `rbac.UserRoles` |
| `GET` | `/api/tenant/users/assignable` | staff token + tenant | `userOps.ListAssignableUsers` |
| `POST` | `/api/tenant/users/invite` | staff token + tenant | `userOps.InviteUser` |
| `PATCH` | `/api/tenant/users/me` | staff token + tenant | `userOps.UpdateMyProfile` |
| `GET` | `/api/tenant/users/me/permissions` | staff token + tenant | `rbac.MyPermissions` |
| `POST` | `/api/tenant/users/mfa` | staff token + tenant | `userOps.SetUsersMFA` |
| `DELETE` | `/api/tenant/users/{id}` | staff token + tenant | `userOps.DeactivateUser` |
| `GET` | `/api/tenant/users/{id}` | staff token + tenant | `userOps.GetUser` |
| `PATCH` | `/api/tenant/users/{id}` | staff token + tenant | `userOps.UpdateUser` |

### vendor-bills

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/vendor-bills` | staff token + tenant | `vbOps.List` |
| `POST` | `/api/tenant/vendor-bills` | staff token + tenant | `vbOps.Create` |
| `POST` | `/api/tenant/vendor-bills/search` | staff token + tenant | `vbOps.Search` |
| `DELETE` | `/api/tenant/vendor-bills/{uuid}` | staff token + tenant | `vbOps.Delete` |
| `GET` | `/api/tenant/vendor-bills/{uuid}` | staff token + tenant | `vbOps.Get` |
| `PATCH` | `/api/tenant/vendor-bills/{uuid}` | staff token + tenant | `vbOps.Update` |
| `POST` | `/api/tenant/vendor-bills/{uuid}/approve` | staff token + tenant | `vbOps.Approve` |
| `GET` | `/api/tenant/vendor-bills/{uuid}/audit` | staff token + tenant | `vbOps.Audit` |
| `POST` | `/api/tenant/vendor-bills/{uuid}/payment` | staff token + tenant | `vbOps.RecordPayment` |
| `GET` | `/api/tenant/vendor-bills/{uuid}/payments` | staff token + tenant | `vbOps.Payments` |
| `DELETE` | `/api/tenant/vendor-bills/{uuid}/payments/{paymentId}` | staff token + tenant | `vbOps.RemovePayment` |
| `POST` | `/api/tenant/vendor-bills/{uuid}/reject` | staff token + tenant | `vbOps.Reject` |
| `POST` | `/api/tenant/vendor-bills/{uuid}/transition` | staff token + tenant | `vbOps.Transition` |

### vendor-credits

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/vendor-credits` | staff token + tenant | `vcOps.List` |
| `POST` | `/api/tenant/vendor-credits` | staff token + tenant | `vcOps.Create` |
| `POST` | `/api/tenant/vendor-credits/search` | staff token + tenant | `vcOps.Search` |
| `DELETE` | `/api/tenant/vendor-credits/{uuid}` | staff token + tenant | `vcOps.Delete` |
| `GET` | `/api/tenant/vendor-credits/{uuid}` | staff token + tenant | `vcOps.Get` |
| `PATCH` | `/api/tenant/vendor-credits/{uuid}` | staff token + tenant | `vcOps.Update` |
| `POST` | `/api/tenant/vendor-credits/{uuid}/apply` | staff token + tenant | `vcOps.Apply` |
| `POST` | `/api/tenant/vendor-credits/{uuid}/approve` | staff token + tenant | `vcOps.Approve` |
| `GET` | `/api/tenant/vendor-credits/{uuid}/audit` | staff token + tenant | `vcOps.Audit` |
| `POST` | `/api/tenant/vendor-credits/{uuid}/reject` | staff token + tenant | `vcOps.Reject` |
| `POST` | `/api/tenant/vendor-credits/{uuid}/reverse` | staff token + tenant | `vcOps.Reverse` |
| `POST` | `/api/tenant/vendor-credits/{uuid}/transition` | staff token + tenant | `vcOps.Transition` |

### vendor-payments

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/vendor-payments` | staff token + tenant | `vpOps.List` |
| `POST` | `/api/tenant/vendor-payments` | staff token + tenant | `vpOps.Create` |
| `POST` | `/api/tenant/vendor-payments/search` | staff token + tenant | `vpOps.Search` |
| `DELETE` | `/api/tenant/vendor-payments/{uuid}` | staff token + tenant | `vpOps.Delete` |
| `GET` | `/api/tenant/vendor-payments/{uuid}` | staff token + tenant | `vpOps.Get` |
| `PATCH` | `/api/tenant/vendor-payments/{uuid}` | staff token + tenant | `vpOps.Update` |
| `POST` | `/api/tenant/vendor-payments/{uuid}/apply` | staff token + tenant | `vpOps.Apply` |
| `POST` | `/api/tenant/vendor-payments/{uuid}/approve` | staff token + tenant | `vpOps.Approve` |
| `GET` | `/api/tenant/vendor-payments/{uuid}/audit` | staff token + tenant | `vpOps.Audit` |
| `POST` | `/api/tenant/vendor-payments/{uuid}/reject` | staff token + tenant | `vpOps.Reject` |
| `POST` | `/api/tenant/vendor-payments/{uuid}/transition` | staff token + tenant | `vpOps.Transition` |
| `POST` | `/api/tenant/vendor-payments/{uuid}/unapply` | staff token + tenant | `vpOps.Unapply` |

### vendors

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/vendors` | staff token + tenant | `vnd.List` |
| `POST` | `/api/tenant/vendors` | staff token + tenant | `vnd.Create` |
| `POST` | `/api/tenant/vendors/search` | staff token + tenant | `vnd.Search` |
| `DELETE` | `/api/tenant/vendors/{uuid}` | staff token + tenant | `vnd.Delete` |
| `GET` | `/api/tenant/vendors/{uuid}` | staff token + tenant | `vnd.Get` |
| `PATCH` | `/api/tenant/vendors/{uuid}` | staff token + tenant | `vnd.Update` |
| `GET` | `/api/tenant/vendors/{uuid}/audit` | staff token + tenant | `vnd.Audit` |
| `GET` | `/api/tenant/vendors/{uuid}/transactions` | staff token + tenant | `vndTx.List` |
| `GET` | `/api/tenant/vendors/{uuid}/transactions/aging` | staff token + tenant | `vndTx.Aging` |
| `GET` | `/api/tenant/vendors/{uuid}/transactions/chain` | staff token + tenant | `vndTx.Chain` |
| `GET` | `/api/tenant/vendors/{uuid}/transactions/export.csv` | staff token + tenant | `vndTx.Export` |
| `GET` | `/api/tenant/vendors/{uuid}/transactions/scheduled` | staff token + tenant | `vndTx.Scheduled` |
| `GET` | `/api/tenant/vendors/{uuid}/transactions/summary` | staff token + tenant | `vndTx.Summary` |
| `POST` | `/api/tenant/vendors/{uuid}/transition` | staff token + tenant | `vnd.Transition` |

### workflows

| Method | Path | Requires | Handler |
|---|---|---|---|
| `GET` | `/api/tenant/workflows` | staff token + tenant | `wf.ListWorkflows` |
| `GET` | `/api/tenant/workflows/enabled` | staff token + tenant | `wf.ListEnabledWorkflows` |
| `GET` | `/api/tenant/workflows/{id}` | staff token + tenant | `wf.GetWorkflow` |
| `GET` | `/api/tenant/workflows/{id}/approval-chain` | staff token + tenant | `wf.GetApprovalChain` |
| `PUT` | `/api/tenant/workflows/{id}/approval-chain` | staff token + tenant | `wf.SetApprovalChain` |
| `GET` | `/api/tenant/workflows/{id}/approvers` | staff token + tenant | `wf.GetWorkflowApprovers` |
| `PATCH` | `/api/tenant/workflows/{id}/approvers` | staff token + tenant | `wf.SetWorkflowApprovers` |
| `POST` | `/api/tenant/workflows/{id}/custom-fields/enabled` | staff token + tenant | `wf.SetCustomFieldsEnabled` |
| `POST` | `/api/tenant/workflows/{id}/enabled` | staff token + tenant | `wf.SetWorkflowEnabled` |
| `POST` | `/api/tenant/workflows/{id}/fields` | staff token + tenant | `wf.CreateField` |
| `DELETE` | `/api/tenant/workflows/{id}/fields/{fieldId}` | staff token + tenant | `wf.DeleteField` |
| `GET` | `/api/tenant/workflows/{id}/numbering` | staff token + tenant | `wf.GetNumberingConfig` |
| `PUT` | `/api/tenant/workflows/{id}/numbering` | staff token + tenant | `wf.SetNumberingConfig` |
| `GET` | `/api/tenant/workflows/{id}/records` | staff token + tenant | `wf.ListRecords` |
| `POST` | `/api/tenant/workflows/{id}/records` | staff token + tenant | `wf.CreateRecord` |
| `POST` | `/api/tenant/workflows/{id}/records/search` | staff token + tenant | `wf.SearchRecords` |

