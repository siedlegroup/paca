package gitprovider

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/Paca-AI/api/internal/platform/pluginerr"
)

// Doer performs one internal call to a plugin route and returns the HTTP status
// and body the plugin answered with. In production it is backed by the plugin
// runtime (plugin.Runtime.CallInternal), which does not go through the HTTP
// router: provider operations are reachable by core code only, never by a
// browser.
type Doer interface {
	Do(ctx context.Context, pluginName, method, path string, body []byte) (status int, resp []byte, err error)
}

// RoutePrefix is where a provider plugin mounts its operations (SDK: serve.RoutePrefix).
const RoutePrefix = "/_git"

// Client calls the operations of one provider plugin.
type Client struct {
	doer   Doer
	plugin string
}

// NewClient returns a client for the plugin with the given name (its id).
func NewClient(d Doer, pluginName string) *Client { return &Client{doer: d, plugin: pluginName} }

// Plugin returns the provider's plugin name.
func (c *Client) Plugin() string { return c.plugin }

// call runs one operation. Every failure is returned as an *Error so callers
// handle one error type: a provider's own error comes through as-is, and
// transport or decoding problems become CodeTransient / CodeInternal.
func call[Req, Res any](ctx context.Context, c *Client, op string, req Req) (Res, error) {
	var zero Res
	body, err := json.Marshal(req)
	if err != nil {
		return zero, &Error{Code: CodeInternal, Message: "could not encode request"}
	}
	status, raw, err := c.doer.Do(ctx, c.plugin, "POST", RoutePrefix+"/"+op, body)
	if err != nil {
		return zero, &Error{Code: CodeTransient, Message: transportMessage(err)}
	}
	var env Envelope
	if jerr := json.Unmarshal(raw, &env); jerr != nil {
		return zero, &Error{Code: CodeInternal, Message: "provider returned an unreadable response"}
	}
	if !env.OK {
		if env.Error == nil {
			return zero, &Error{Code: CodeInternal, Message: "provider failed without a reason"}
		}
		return zero, env.Error
	}
	if status >= 400 {
		return zero, &Error{Code: CodeInternal, Message: "provider reported success with an error status"}
	}
	if err := json.Unmarshal(env.Result, &zero); err != nil {
		return zero, &Error{Code: CodeInternal, Message: "provider returned a malformed result"}
	}
	return zero, nil
}

// unavailableMessage is the fixed leading sentence of every transport failure.
// It and the failure class around it (CodeTransient, which the HTTP layer maps
// to GIT_PROVIDER_UNAVAILABLE / 503) are the contract. Only the phrase appended
// after it varies, and only within the allow-list below.
const unavailableMessage = "provider plugin is unavailable"

// The fixed cause phrases appended to unavailableMessage, one per shape of
// transport failure. A phrase is a constant chosen by inspecting the error's
// shape: the transport error's own text is never copied into the message,
// because it can carry filesystem paths and wazero internals into an agent
// transcript.
const (
	// causeDeadline: the plugin call outran its budget. A build whose runtime
	// closes a module on context done produces this shape; master's
	// RuntimeConfig does not enable that yet (PE-741), so today only a wrapped
	// context error reaches this phrase — hence the test that pins the mapping.
	causeDeadline = "the plugin call exceeded its time limit"
	// causeTrap: the plugin trapped or its module was closed while handling the
	// call, e.g. "malloc failed: wasm error: unreachable".
	causeTrap = "the plugin stopped unexpectedly"
	// causeNotLoaded: the runtime has no instance for this plugin.
	causeNotLoaded = "the plugin is not loaded"
	// causeUnclassified: anything else. It says so rather than repeating the old
	// constant silently, so a deployed 503 shows whether classification ran.
	causeUnclassified = "the plugin call failed and the cause was not identified"
)

// allowedTransportMessages is every message transportMessage can produce. It is
// the whole surface a transport failure may publish: nothing outside this list
// reaches error_details.provider_message for CodeTransient.
var allowedTransportMessages = []string{
	unavailableMessage + ": " + causeDeadline,
	unavailableMessage + ": " + causeTrap,
	unavailableMessage + ": " + causeNotLoaded,
	unavailableMessage + ": " + causeUnclassified,
}

// transportMessage renders a transport failure as the fixed leading sentence
// plus the fixed phrase for its shape.
func transportMessage(err error) string {
	return unavailableMessage + ": " + transportCause(err)
}

// transportCause names the shape of a transport failure without publishing any
// of its text.
func transportCause(err error) string {
	// A call that outran the plugin's budget arrives as wazero's "module closed
	// with context deadline exceeded", which matches context.DeadlineExceeded
	// through errors.Is.
	if errors.Is(err, context.DeadlineExceeded) {
		return causeDeadline
	}
	// The caller went away. That is not the plugin's failure shape and not a
	// timeout, so it stays unclassified rather than borrowing the deadline
	// phrase.
	if errors.Is(err, context.Canceled) {
		return causeUnclassified
	}
	// A module that traps or exits reports an exit code. Matching the method
	// rather than wazero's sys.ExitError type keeps this package free of the
	// runtime.
	var exit interface{ ExitCode() uint32 }
	if errors.As(err, &exit) {
		// A trap or a crash leaves a non-zero code. Code 0 is a module that
		// closed without complaining (a clean exit mid-call), which is not a
		// trap and is not one of the shapes we can name.
		if exit.ExitCode() != 0 {
			return causeTrap
		}
		return causeUnclassified
	}
	// The runtime reports a plugin it has no instance for with this sentinel;
	// matching the value, never the text, is what keeps the classification
	// stable when wording changes.
	if errors.Is(err, pluginerr.ErrNotLoaded) {
		return causeNotLoaded
	}
	// A trapped module without an exit code leaves wazero's trap wrapper.
	for _, marker := range []string{"wasm error:", "wasm stack trace:"} {
		if strings.Contains(err.Error(), marker) {
			return causeTrap
		}
	}
	return causeUnclassified
}

// IsCode reports whether err is a provider *Error with the given code.
func IsCode(err error, code ErrorCode) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

// Describe returns the provider's static information and capabilities.
func (c *Client) Describe(ctx context.Context) (Info, error) {
	return call[Empty, Info](ctx, c, "describe", Empty{})
}

// BeginIdentitySetup starts creating an identity.
func (c *Client) BeginIdentitySetup(ctx context.Context, req BeginSetupRequest) (SetupStep, error) {
	return call[BeginSetupRequest, SetupStep](ctx, c, "begin_identity_setup", req)
}

// CompleteIdentitySetup finishes setup.
func (c *Client) CompleteIdentitySetup(ctx context.Context, req CompleteSetupRequest) (Identity, error) {
	return call[CompleteSetupRequest, Identity](ctx, c, "complete_identity_setup", req)
}

// ListRepositories pages the repositories an identity can see.
func (c *Client) ListRepositories(ctx context.Context, req ListReposRequest) (RepositoryPage, error) {
	return call[ListReposRequest, RepositoryPage](ctx, c, "list_repositories", req)
}

// ResolveRepository normalizes a URL/path and finds which candidate identity can see it.
func (c *Client) ResolveRepository(ctx context.Context, req ResolveRepoRequest) (ResolvedRepository, error) {
	return call[ResolveRepoRequest, ResolvedRepository](ctx, c, "resolve_repository", req)
}

// VerifyAndParseWebhook verifies a delivery and returns normalized events.
func (c *Client) VerifyAndParseWebhook(ctx context.Context, req WebhookRequest) ([]Event, error) {
	return call[WebhookRequest, []Event](ctx, c, "verify_and_parse_webhook", req)
}

// MintCredential returns a credential for git or API use against a repository.
func (c *Client) MintCredential(ctx context.Context, req MintRequest) (Credential, error) {
	return call[MintRequest, Credential](ctx, c, "mint_credential", req)
}

// GetActorPermission returns a login's access to a repository.
func (c *Client) GetActorPermission(ctx context.Context, req ActorPermissionRequest) (Permission, error) {
	return call[ActorPermissionRequest, Permission](ctx, c, "get_actor_permission", req)
}

// GetBranchProtection returns a branch's protection summary.
func (c *Client) GetBranchProtection(ctx context.Context, req BranchProtectionRequest) (BranchProtection, error) {
	return call[BranchProtectionRequest, BranchProtection](ctx, c, "get_branch_protection", req)
}

// EnsureWebhook registers a webhook (repo/group-scoped providers).
func (c *Client) EnsureWebhook(ctx context.Context, req EnsureWebhookRequest) (WebhookRef, error) {
	return call[EnsureWebhookRequest, WebhookRef](ctx, c, "ensure_webhook", req)
}

// RemoveWebhook removes a webhook registered by EnsureWebhook.
func (c *Client) RemoveWebhook(ctx context.Context, req RemoveWebhookRequest) error {
	_, err := call[RemoveWebhookRequest, Empty](ctx, c, "remove_webhook", req)
	return err
}

// DescribeIdentity says who an existing identity is (capability identity_description).
func (c *Client) DescribeIdentity(ctx context.Context, req DescribeIdentityRequest) (Identity, error) {
	return call[DescribeIdentityRequest, Identity](ctx, c, "describe_identity", req)
}

// DeleteIdentity asks the provider to forget an identity remotely.
func (c *Client) DeleteIdentity(ctx context.Context, req DeleteIdentityRequest) error {
	_, err := call[DeleteIdentityRequest, Empty](ctx, c, "delete_identity", req)
	return err
}

// BeginAccessGrant starts granting an identity access to one more account or
// organization (providers declaring Capabilities.AccessGrants).
func (c *Client) BeginAccessGrant(ctx context.Context, req BeginAccessRequest) (SetupStep, error) {
	return call[BeginAccessRequest, SetupStep](ctx, c, "begin_access_grant", req)
}

// CompleteAccessGrant finishes a grant from the platform's redirect.
func (c *Client) CompleteAccessGrant(ctx context.Context, req CompleteAccessRequest) (AccessGrant, error) {
	return call[CompleteAccessRequest, AccessGrant](ctx, c, "complete_access_grant", req)
}
