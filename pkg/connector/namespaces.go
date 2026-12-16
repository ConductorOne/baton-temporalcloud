package connector

import (
	"context"
	"fmt"
	"strings"
	"time"

	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"github.com/conductorone/baton-sdk/pkg/annotations"
	"github.com/conductorone/baton-sdk/pkg/pagination"
	"github.com/conductorone/baton-sdk/pkg/types/entitlement"
	"github.com/conductorone/baton-sdk/pkg/types/grant"
	rs "github.com/conductorone/baton-sdk/pkg/types/resource"
	"github.com/grpc-ecosystem/go-grpc-middleware/logging/zap/ctxzap"
	cloudservicev1 "go.temporal.io/cloud-sdk/api/cloudservice/v1"
	identityv1 "go.temporal.io/cloud-sdk/api/identity/v1"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	NamespacePermissionAssignmentMaxDuration = 10 * time.Minute
)

var namespaceAccessLevels = []identityv1.NamespaceAccess_Permission{
	identityv1.NamespaceAccess_PERMISSION_ADMIN,
	identityv1.NamespaceAccess_PERMISSION_WRITE,
	identityv1.NamespaceAccess_PERMISSION_READ,
}

var projectRoleByNamespacePermission = map[identityv1.NamespaceAccess_Permission]identityv1.ProjectAccess_ProjectRole{
	identityv1.NamespaceAccess_PERMISSION_ADMIN: identityv1.ProjectAccess_PROJECT_ROLE_ADMIN,
	identityv1.NamespaceAccess_PERMISSION_WRITE: identityv1.ProjectAccess_PROJECT_ROLE_WRITE,
	identityv1.NamespaceAccess_PERMISSION_READ:  identityv1.ProjectAccess_PROJECT_ROLE_READ,
}

type namespaceBuilder struct {
	client cloudservicev1.CloudServiceClient
}

func (o *namespaceBuilder) ResourceType(ctx context.Context) *v2.ResourceType {
	return namespaceResourceType
}

func (o *namespaceBuilder) List(ctx context.Context, parentResourceID *v2.ResourceId, opts rs.SyncOpAttrs) ([]*v2.Resource, *rs.SyncOpResults, error) {
	bag := &pagination.Bag{}
	err := bag.Unmarshal(opts.PageToken.Token)
	if err != nil {
		return nil, nil, err
	}

	if bag.Current() == nil {
		bag.Push(pagination.PageState{
			ResourceTypeID: namespaceResourceType.Id,
		})
	}

	req := &cloudservicev1.GetNamespacesRequest{}
	if bag.PageToken() != "" {
		req.PageToken = bag.PageToken()
	}

	resp, err := o.client.GetNamespaces(ctx, req)
	if err != nil {
		return nil, nil, err
	}

	rv := make([]*v2.Resource, 0, len(resp.GetNamespaces()))
	for _, namespace := range resp.GetNamespaces() {
		nsResource, err := protoNamespaceToResource(namespace)
		if err != nil {
			return nil, nil, err
		}
		rv = append(rv, nsResource)
	}

	return paginate(rv, bag, resp.GetNextPageToken())
}

func (o *namespaceBuilder) Entitlements(_ context.Context, resource *v2.Resource, _ rs.SyncOpAttrs) ([]*v2.Entitlement, *rs.SyncOpResults, error) {
	rv := make([]*v2.Entitlement, 0, len(namespaceAccessLevels))
	for _, level := range namespaceAccessLevels {
		annos := &v2.V1Identifier{
			Id: namespaceEntitlementID(resource.GetId().GetResource(), namespacePermissionName(level)),
		}
		e := entitlement.NewPermissionEntitlement(
			resource, namespacePermissionName(level),
			entitlement.WithDisplayName(namespacePermissionDisplayName(level, resource.GetDisplayName())),
			entitlement.WithDescription(fmt.Sprintf("Access to %s namespace in Temporal Cloud", resource.GetDisplayName())),
			entitlement.WithAnnotation(annos),
			entitlement.WithGrantableTo(userResourceType),
		)
		rv = append(rv, e)
	}

	return rv, nil, nil
}

func (o *namespaceBuilder) Grants(ctx context.Context, resource *v2.Resource, opts rs.SyncOpAttrs) ([]*v2.Grant, *rs.SyncOpResults, error) {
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

	var rv []*v2.Grant
	if bag.PageToken() == "" {
		rv, err = o.projectGrants(ctx, resource)
		if err != nil {
			return nil, nil, err
		}
	}

	req := &cloudservicev1.GetUsersRequest{Namespace: resource.GetDisplayName()}
	if bag.PageToken() != "" {
		req.PageToken = bag.PageToken()
	}

	resp, err := o.client.GetUsers(ctx, req)
	if err != nil {
		return nil, nil, err
	}

	for _, user := range resp.GetUsers() {
		permission, hasPerm := user.GetSpec().GetAccess().GetNamespaceAccesses()[resource.GetId().GetResource()]
		if !hasPerm {
			continue
		}

		g, err := createNamespaceGrant(user, resource, permission.GetPermission())
		if err != nil {
			return nil, nil, err
		}
		rv = append(rv, g)
	}

	return paginate(rv, bag, resp.GetNextPageToken())
}

// projectGrants returns the namespace's grants to its project. They expand to the users who hold the matching project
// role, since the project roles Admin, Write and Read give the same permission on every namespace in the project.
func (o *namespaceBuilder) projectGrants(ctx context.Context, namespace *v2.Resource) ([]*v2.Grant, error) {
	l := ctxzap.Extract(ctx)
	resp, err := o.client.GetNamespace(ctx, &cloudservicev1.GetNamespaceRequest{Namespace: namespace.GetId().GetResource()})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			l.Debug("baton-temporalcloud: namespace no longer exists, skipping project grants", zap.String("namespace", namespace.GetId().GetResource()))
			return nil, nil
		}
		return nil, fmt.Errorf("baton-temporalcloud: failed to get namespace: %w", err)
	}

	projectID := resp.GetNamespace().GetProjectId()
	if projectID == "" {
		return nil, nil
	}
	project := &v2.Resource{Id: &v2.ResourceId{ResourceType: projectResourceType.Id, Resource: projectID}}

	rv := make([]*v2.Grant, 0, len(projectRoleByNamespacePermission))
	for _, level := range namespaceAccessLevels {
		rv = append(rv, grant.NewGrant(namespace, namespacePermissionName(level), project.GetId(), grant.WithAnnotation(
			&v2.GrantExpandable{
				EntitlementIds:  []string{entitlement.NewEntitlementID(project, projectRoleName(projectRoleByNamespacePermission[level]))},
				Shallow:         true,
				ResourceTypeIds: []string{userResourceType.Id},
			},
			&v2.GrantImmutable{},
		)))
	}
	return rv, nil
}

func (o *namespaceBuilder) Grant(ctx context.Context, principal *v2.Resource, e *v2.Entitlement) ([]*v2.Grant, annotations.Annotations, error) {
	entitlementID := e.GetId()
	userID := principal.GetId().GetResource()
	userType := principal.GetId().GetResourceType()
	namespace := e.GetResource()
	namespaceID := namespace.GetId().GetResource()
	namespaceType := namespace.GetId().GetResourceType()

	enIDParts := strings.Split(entitlementID, ":")
	if len(enIDParts) != 3 {
		return nil, nil, fmt.Errorf("baton-temporalcloud: invalid entitlement ID %s", entitlementID)
	}

	nsRole := enIDParts[2]

	namespaceRole := namespaceAccessPermissionFromString(nsRole)
	if namespaceRole == identityv1.NamespaceAccess_PERMISSION_UNSPECIFIED {
		return nil, nil, fmt.Errorf("baton-temporalcloud: invalid namespace permission %s", nsRole)
	}

	userResp, err := o.client.GetUser(ctx, &cloudservicev1.GetUserRequest{UserId: userID})
	if err != nil {
		return nil, nil, fmt.Errorf("baton-temporalcloud: couldn't retrieve user: %w", err)
	}
	user := userResp.GetUser()
	spec := user.GetSpec()
	perm := &identityv1.NamespaceAccess{Permission: namespaceRole}
	ns := spec.GetAccess().GetNamespaceAccesses()
	if ns == nil {
		ns = map[string]*identityv1.NamespaceAccess{
			namespaceID: perm,
		}
	} else {
		existing, ok := ns[namespaceID]
		if ok && existing.GetPermission() == namespaceRole {
			annos := annotations.New(&v2.GrantAlreadyExists{})
			return nil, annos, nil
		}
		ns[namespaceID] = perm
	}
	spec.Access.NamespaceAccesses = ns

	req := &cloudservicev1.UpdateUserRequest{UserId: userID, Spec: spec, ResourceVersion: user.GetResourceVersion()}
	resp, err := o.client.UpdateUser(ctx, req)
	if err != nil {
		if strings.Contains(err.Error(), "nothing to change") {
			return nil, annotations.New(&v2.GrantAlreadyExists{}), nil
		}

		return nil, nil, fmt.Errorf("baton-temporalcloud: could not grant entitlement to user: %w", err)
	}

	retryDelay := resp.GetAsyncOperation().GetCheckDuration().AsDuration()
	requestID := resp.GetAsyncOperation().GetId()
	l := ctxzap.Extract(ctx).With(
		zap.String("request_id", requestID),
		zap.String("principal_id", userID),
		zap.String("principal_type", userType),
		zap.String("entitlement_id", entitlementID),
		zap.String("entitlement_resource_id", namespaceID),
		zap.String("entitlement_resource_type", namespaceType),
	)
	waitCtx, cancel := context.WithTimeout(ctx, NamespacePermissionAssignmentMaxDuration)
	defer cancel()
	err = awaitAsyncOperation(waitCtx, l, o.client, requestID, retryDelay)
	if err != nil {
		return nil, nil, fmt.Errorf("baton-temporalcloud: namespace assignment creation failed: %w", err)
	}

	g, err := createNamespaceGrant(user, namespace, namespaceRole)
	if err != nil {
		return nil, nil, err
	}

	annos := annotations.New()
	annos.Append(&v2.RequestId{RequestId: requestID})

	return []*v2.Grant{g}, annos, nil
}

func (o *namespaceBuilder) Revoke(ctx context.Context, g *v2.Grant) (annotations.Annotations, error) {
	userID := g.GetPrincipal().GetId().GetResource()
	userType := g.GetPrincipal().GetId().GetResourceType()
	entitlementID := g.GetEntitlement().GetId()
	namespace := g.GetEntitlement().GetResource()
	namespaceID := namespace.GetId().GetResource()
	namespaceType := namespace.GetId().GetResourceType()

	userResp, err := o.client.GetUser(ctx, &cloudservicev1.GetUserRequest{UserId: userID})
	if err != nil {
		return nil, fmt.Errorf("baton-temporalcloud: couldn't retrieve user: %w", err)
	}
	user := userResp.GetUser()
	spec := user.GetSpec()
	_, ok := spec.GetAccess().GetNamespaceAccesses()[namespaceID]
	if !ok {
		return annotations.New(&v2.GrantAlreadyRevoked{}), nil
	}

	delete(spec.Access.NamespaceAccesses, namespaceID)
	req := &cloudservicev1.UpdateUserRequest{UserId: userID, Spec: spec, ResourceVersion: user.GetResourceVersion()}
	resp, err := o.client.UpdateUser(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("baton-temporalcloud: could not revoke grant for user: %w", err)
	}

	retryDelay := resp.GetAsyncOperation().GetCheckDuration().AsDuration()
	requestID := resp.GetAsyncOperation().GetId()
	l := ctxzap.Extract(ctx).With(
		zap.String("request_id", requestID),
		zap.String("principal_id", userID),
		zap.String("principal_type", userType),
		zap.String("entitlement_id", entitlementID),
		zap.String("entitlement_resource_id", namespaceID),
		zap.String("entitlement_resource_type", namespaceType),
	)
	waitCtx, cancel := context.WithTimeout(ctx, NamespacePermissionAssignmentMaxDuration)
	defer cancel()
	err = awaitAsyncOperation(waitCtx, l, o.client, requestID, retryDelay)
	if err != nil {
		return nil, fmt.Errorf("baton-temporalcloud: namespace assignment deletion failed: %w", err)
	}

	annos := annotations.New()
	annos.Append(&v2.RequestId{RequestId: requestID})

	return annos, nil
}

func newNamespaceBuilder(client cloudservicev1.CloudServiceClient) *namespaceBuilder {
	return &namespaceBuilder{client: client}
}
