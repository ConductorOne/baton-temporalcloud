package connector

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"github.com/conductorone/baton-sdk/pkg/annotations"
	"github.com/conductorone/baton-sdk/pkg/connectorbuilder"
	"github.com/conductorone/baton-sdk/pkg/pagination"
	"github.com/conductorone/baton-sdk/pkg/types/entitlement"
	"github.com/conductorone/baton-sdk/pkg/types/grant"
	rs "github.com/conductorone/baton-sdk/pkg/types/resource"
	"github.com/grpc-ecosystem/go-grpc-middleware/logging/zap/ctxzap"
	cloudservicev1 "go.temporal.io/cloud-sdk/api/cloudservice/v1"
	identityv1 "go.temporal.io/cloud-sdk/api/identity/v1"
	namespacev1 "go.temporal.io/cloud-sdk/api/namespace/v1"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	ProjectRoleAssignmentMaxDuration = 10 * time.Minute
)

var _ connectorbuilder.ResourceProvisionerV2 = (*projectBuilder)(nil)

// projectRoles is ordered from least to most privileged. The position is the role's order in its exclusion group.
var projectRoles = []identityv1.ProjectAccess_ProjectRole{
	identityv1.ProjectAccess_PROJECT_ROLE_MEMBER,
	identityv1.ProjectAccess_PROJECT_ROLE_LIST,
	identityv1.ProjectAccess_PROJECT_ROLE_CONTRIBUTE,
	identityv1.ProjectAccess_PROJECT_ROLE_DEVELOPER,
	identityv1.ProjectAccess_PROJECT_ROLE_READ,
	identityv1.ProjectAccess_PROJECT_ROLE_WRITE,
	identityv1.ProjectAccess_PROJECT_ROLE_ADMIN,
}

// immutableProjectRoles are inherited from an account role and cannot be assigned directly.
var immutableProjectRoles = []identityv1.ProjectAccess_ProjectRole{
	identityv1.ProjectAccess_PROJECT_ROLE_DEVELOPER,
}

type projectBuilder struct {
	client cloudservicev1.CloudServiceClient
}

func (o *projectBuilder) ResourceType(ctx context.Context) *v2.ResourceType {
	return projectResourceType
}

func (o *projectBuilder) List(ctx context.Context, _ *v2.ResourceId, opts rs.SyncOpAttrs) ([]*v2.Resource, *rs.SyncOpResults, error) {
	bag := &pagination.Bag{}
	err := bag.Unmarshal(opts.PageToken.Token)
	if err != nil {
		return nil, nil, err
	}

	if bag.Current() == nil {
		bag.Push(pagination.PageState{
			ResourceTypeID: projectResourceType.Id,
		})
	}

	resp, err := o.client.GetProjects(ctx, &cloudservicev1.GetProjectsRequest{PageToken: bag.PageToken()})
	if err != nil {
		if bag.PageToken() == "" && o.projectsDisabled(ctx, err) {
			ctxzap.Extract(ctx).Info("baton-temporalcloud: projects are not enabled on this account, skipping them", zap.Error(err))
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("baton-temporalcloud: failed to list projects: %w", err)
	}

	rv := make([]*v2.Resource, 0, len(resp.GetProjects()))
	for _, project := range resp.GetProjects() {
		projectResource, err := protoProjectToResource(project)
		if err != nil {
			return nil, nil, err
		}
		rv = append(rv, projectResource)
	}

	return paginate(rv, bag, resp.GetNextPageToken())
}

// projectsDisabled reports whether GetProjects failed because the account does not have the projects feature.
// The error alone cannot tell that from a missing permission, and an empty result would make ConductorOne delete every
// project. With the feature on, every namespace belongs to a project, so a namespace without one is the proof.
func (o *projectBuilder) projectsDisabled(ctx context.Context, err error) bool {
	switch status.Code(err) {
	case codes.Unimplemented, codes.PermissionDenied, codes.FailedPrecondition, codes.NotFound, codes.InvalidArgument:
	default:
		return false
	}

	resp, err := o.client.GetNamespaces(ctx, &cloudservicev1.GetNamespacesRequest{})
	if err != nil || len(resp.GetNamespaces()) == 0 {
		return false
	}
	return !slices.ContainsFunc(resp.GetNamespaces(), func(ns *namespacev1.Namespace) bool { return ns.GetProjectId() != "" })
}

func (o *projectBuilder) Entitlements(_ context.Context, resource *v2.Resource, _ rs.SyncOpAttrs) ([]*v2.Entitlement, *rs.SyncOpResults, error) {
	// A principal holds at most one role on a project, so granting a role replaces the previous one.
	exclusionGroupID := fmt.Sprintf("project-role-%s", resource.GetId().GetResource())

	rv := make([]*v2.Entitlement, 0, len(projectRoles))
	for i, role := range projectRoles {
		opts := []entitlement.EntitlementOption{
			entitlement.WithDisplayName(projectRoleDisplayName(role, resource.GetDisplayName())),
			entitlement.WithDescription(fmt.Sprintf("%s role on the %s project in Temporal Cloud", humanReadableEnum("PROJECT_ROLE", role.String()), resource.GetDisplayName())),
			entitlement.WithGrantableTo(userResourceType),
			entitlement.WithExclusionGroupOrder(exclusionGroupID, uint32(i+1)),
		}
		if slices.Contains(immutableProjectRoles, role) {
			opts = append(opts, entitlement.WithAnnotation(&v2.EntitlementImmutable{}))
		}
		rv = append(rv, entitlement.NewPermissionEntitlement(resource, projectRoleName(role), opts...))
	}

	return rv, nil, nil
}

func (o *projectBuilder) Grants(ctx context.Context, resource *v2.Resource, opts rs.SyncOpAttrs) ([]*v2.Grant, *rs.SyncOpResults, error) {
	bag := &pagination.Bag{}
	err := bag.Unmarshal(opts.PageToken.Token)
	if err != nil {
		return nil, nil, err
	}
	if bag.Current() == nil {
		bag.Push(pagination.PageState{
			ResourceTypeID: resource.GetId().GetResourceType(),
			ResourceID:     resource.GetId().GetResource(),
		})
	}

	// GetUsers cannot filter by project.
	resp, err := o.client.GetUsers(ctx, &cloudservicev1.GetUsersRequest{PageToken: bag.PageToken()})
	if err != nil {
		return nil, nil, fmt.Errorf("baton-temporalcloud: failed to list users for project grants: %w", err)
	}

	var rv []*v2.Grant
	for _, user := range resp.GetUsers() {
		role := user.GetSpec().GetAccess().GetProjectAccesses()[resource.GetId().GetResource()].GetRole()
		// A user with only custom roles on the project has no predefined role.
		if role == identityv1.ProjectAccess_PROJECT_ROLE_UNSPECIFIED {
			continue
		}

		g, err := createProjectGrant(user, resource, role)
		if err != nil {
			return nil, nil, err
		}
		rv = append(rv, g)
	}

	return paginate(rv, bag, resp.GetNextPageToken())
}

func (o *projectBuilder) Grant(ctx context.Context, principal *v2.Resource, e *v2.Entitlement) ([]*v2.Grant, annotations.Annotations, error) {
	if principal.GetId().GetResourceType() != userResourceType.Id {
		return nil, nil, fmt.Errorf("baton-temporalcloud: only users can be granted project roles, got %s", principal.GetId().GetResourceType())
	}

	project := e.GetResource()
	projectID := project.GetId().GetResource()
	userID := principal.GetId().GetResource()

	role, err := projectRoleFromEntitlement(e)
	if err != nil {
		return nil, nil, err
	}

	userResp, err := o.client.GetUser(ctx, &cloudservicev1.GetUserRequest{UserId: userID})
	if err != nil {
		return nil, nil, fmt.Errorf("baton-temporalcloud: couldn't retrieve user: %w", err)
	}
	user := userResp.GetUser()

	g, err := createProjectGrant(user, project, role)
	if err != nil {
		return nil, nil, err
	}

	spec := user.GetSpec()
	existing := spec.GetAccess().GetProjectAccesses()[projectID]
	if existing.GetRole() == role {
		return []*v2.Grant{g}, annotations.New(&v2.GrantAlreadyExists{}), nil
	}

	if spec.GetAccess() == nil {
		return nil, nil, fmt.Errorf("baton-temporalcloud: user %s has no account access", userID)
	}
	if spec.Access.ProjectAccesses == nil {
		spec.Access.ProjectAccesses = make(map[string]*identityv1.ProjectAccess)
	}
	spec.Access.ProjectAccesses[projectID] = &identityv1.ProjectAccess{Role: role, CustomRoles: existing.GetCustomRoles()}

	requestID, err := o.updateUser(ctx, user, e.GetId())
	if err != nil {
		if strings.Contains(err.Error(), "nothing to change") {
			return []*v2.Grant{g}, annotations.New(&v2.GrantAlreadyExists{}), nil
		}
		return nil, nil, fmt.Errorf("baton-temporalcloud: could not grant project role to user: %w", err)
	}

	return []*v2.Grant{g}, annotations.New(&v2.RequestId{RequestId: requestID}), nil
}

func (o *projectBuilder) Revoke(ctx context.Context, g *v2.Grant) (annotations.Annotations, error) {
	principal := g.GetPrincipal()
	if principal.GetId().GetResourceType() != userResourceType.Id {
		return nil, fmt.Errorf("baton-temporalcloud: only users can have project roles revoked, got %s", principal.GetId().GetResourceType())
	}

	projectID := g.GetEntitlement().GetResource().GetId().GetResource()
	userID := principal.GetId().GetResource()

	role, err := projectRoleFromEntitlement(g.GetEntitlement())
	if err != nil {
		return nil, err
	}

	userResp, err := o.client.GetUser(ctx, &cloudservicev1.GetUserRequest{UserId: userID})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return annotations.New(&v2.GrantAlreadyRevoked{}), nil
		}
		return nil, fmt.Errorf("baton-temporalcloud: couldn't retrieve user: %w", err)
	}
	user := userResp.GetUser()

	// A later grant may have replaced this role with another one, which must survive.
	existing := user.GetSpec().GetAccess().GetProjectAccesses()[projectID]
	if existing.GetRole() != role {
		return annotations.New(&v2.GrantAlreadyRevoked{}), nil
	}

	if len(existing.GetCustomRoles()) > 0 {
		existing.Role = identityv1.ProjectAccess_PROJECT_ROLE_UNSPECIFIED
	} else {
		delete(user.Spec.Access.ProjectAccesses, projectID)
	}

	requestID, err := o.updateUser(ctx, user, g.GetEntitlement().GetId())
	if err != nil {
		return nil, fmt.Errorf("baton-temporalcloud: could not revoke project role from user: %w", err)
	}

	return annotations.New(&v2.RequestId{RequestId: requestID}), nil
}

// updateUser writes the user's spec back and waits for the change to be applied. It returns the async operation ID.
func (o *projectBuilder) updateUser(ctx context.Context, user *identityv1.User, entitlementID string) (string, error) {
	resp, err := o.client.UpdateUser(ctx, &cloudservicev1.UpdateUserRequest{
		UserId:          user.GetId(),
		Spec:            user.GetSpec(),
		ResourceVersion: user.GetResourceVersion(),
	})
	if err != nil {
		return "", err
	}

	requestID := resp.GetAsyncOperation().GetId()
	l := ctxzap.Extract(ctx).With(
		zap.String("request_id", requestID),
		zap.String("principal_id", user.GetId()),
		zap.String("entitlement_id", entitlementID),
	)
	waitCtx, cancel := context.WithTimeout(ctx, ProjectRoleAssignmentMaxDuration)
	defer cancel()
	err = awaitAsyncOperation(waitCtx, l, o.client, requestID, resp.GetAsyncOperation().GetCheckDuration().AsDuration())
	if err != nil {
		return "", err
	}
	return requestID, nil
}

// projectRoleFromEntitlement returns the assignable project role an entitlement stands for.
func projectRoleFromEntitlement(e *v2.Entitlement) (identityv1.ProjectAccess_ProjectRole, error) {
	prefix := entitlement.NewEntitlementID(e.GetResource(), "")
	name, ok := strings.CutPrefix(e.GetId(), prefix)
	role := projectRoleFromString(name)
	if !ok || role == identityv1.ProjectAccess_PROJECT_ROLE_UNSPECIFIED {
		return identityv1.ProjectAccess_PROJECT_ROLE_UNSPECIFIED, fmt.Errorf("baton-temporalcloud: invalid project entitlement ID %s", e.GetId())
	}
	if slices.Contains(immutableProjectRoles, role) {
		return identityv1.ProjectAccess_PROJECT_ROLE_UNSPECIFIED, fmt.Errorf("baton-temporalcloud: project role %s is inherited and cannot be granted or revoked", name)
	}
	return role, nil
}

func createProjectGrant(user *identityv1.User, project *v2.Resource, role identityv1.ProjectAccess_ProjectRole) (*v2.Grant, error) {
	ur, err := protoUserToResource(user)
	if err != nil {
		return nil, err
	}

	var opts []grant.GrantOption
	if slices.Contains(immutableProjectRoles, role) {
		opts = append(opts, grant.WithAnnotation(&v2.GrantImmutable{}))
	}
	return grant.NewGrant(project, projectRoleName(role), ur, opts...), nil
}

func newProjectBuilder(client cloudservicev1.CloudServiceClient) *projectBuilder {
	return &projectBuilder{client: client}
}
