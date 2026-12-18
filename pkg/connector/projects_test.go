package connector

import (
	"context"
	"maps"
	"slices"
	"testing"

	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"github.com/conductorone/baton-sdk/pkg/annotations"
	"github.com/conductorone/baton-sdk/pkg/types/grant"
	rs "github.com/conductorone/baton-sdk/pkg/types/resource"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	accountv1 "go.temporal.io/cloud-sdk/api/account/v1"
	cloudservicev1 "go.temporal.io/cloud-sdk/api/cloudservice/v1"
	identityv1 "go.temporal.io/cloud-sdk/api/identity/v1"
	namespacev1 "go.temporal.io/cloud-sdk/api/namespace/v1"
	operationv1 "go.temporal.io/cloud-sdk/api/operation/v1"
	projectv1 "go.temporal.io/cloud-sdk/api/project/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/conductorone/baton-temporalcloud/pkg/client"
)

const (
	testProjectID   = "project-1"
	testNamespaceID = "orders.a1b23"
	testUserID      = "user-1"
)

// fakeCloudService serves one item per page and stores user updates. Calls it does not implement panic.
type fakeCloudService struct {
	cloudservicev1.CloudServiceClient

	projects   []*projectv1.Project
	projectErr error
	namespaces map[string]*namespacev1.Namespace
	users      []*identityv1.User
	updates    int
}

func page[T any](items []T, token string) ([]T, string) {
	i := 0
	if token != "" {
		i = int(token[0] - '0')
	}
	if i >= len(items) {
		return nil, ""
	}
	next := ""
	if i+1 < len(items) {
		next = string(rune('0' + i + 1))
	}
	return items[i : i+1], next
}

func (f *fakeCloudService) GetAccount(context.Context, *cloudservicev1.GetAccountRequest, ...grpc.CallOption) (*cloudservicev1.GetAccountResponse, error) {
	return &cloudservicev1.GetAccountResponse{Account: &accountv1.Account{Id: testAccountID}}, nil
}

func (f *fakeCloudService) GetProjects(_ context.Context, in *cloudservicev1.GetProjectsRequest, _ ...grpc.CallOption) (*cloudservicev1.GetProjectsResponse, error) {
	if f.projectErr != nil {
		return nil, f.projectErr
	}
	items, next := page(f.projects, in.GetPageToken())
	return &cloudservicev1.GetProjectsResponse{Projects: items, NextPageToken: next}, nil
}

func (f *fakeCloudService) GetNamespaces(context.Context, *cloudservicev1.GetNamespacesRequest, ...grpc.CallOption) (*cloudservicev1.GetNamespacesResponse, error) {
	return &cloudservicev1.GetNamespacesResponse{Namespaces: slices.Collect(maps.Values(f.namespaces))}, nil
}

func (f *fakeCloudService) GetNamespace(_ context.Context, in *cloudservicev1.GetNamespaceRequest, _ ...grpc.CallOption) (*cloudservicev1.GetNamespaceResponse, error) {
	ns, ok := f.namespaces[in.GetNamespace()]
	if !ok {
		return nil, status.Error(codes.NotFound, "namespace not found")
	}
	return &cloudservicev1.GetNamespaceResponse{Namespace: ns}, nil
}

func (f *fakeCloudService) GetUsers(_ context.Context, in *cloudservicev1.GetUsersRequest, _ ...grpc.CallOption) (*cloudservicev1.GetUsersResponse, error) {
	items, next := page(f.users, in.GetPageToken())
	return &cloudservicev1.GetUsersResponse{Users: items, NextPageToken: next}, nil
}

func (f *fakeCloudService) user(id string) *identityv1.User {
	for _, u := range f.users {
		if u.GetId() == id {
			return u
		}
	}
	return nil
}

func (f *fakeCloudService) GetUser(_ context.Context, in *cloudservicev1.GetUserRequest, _ ...grpc.CallOption) (*cloudservicev1.GetUserResponse, error) {
	u := f.user(in.GetUserId())
	if u == nil {
		return nil, status.Error(codes.NotFound, "user not found")
	}
	return &cloudservicev1.GetUserResponse{User: proto.CloneOf(u)}, nil
}

func (f *fakeCloudService) UpdateUser(_ context.Context, in *cloudservicev1.UpdateUserRequest, _ ...grpc.CallOption) (*cloudservicev1.UpdateUserResponse, error) {
	f.updates++
	f.user(in.GetUserId()).Spec = proto.CloneOf(in.GetSpec())
	return &cloudservicev1.UpdateUserResponse{AsyncOperation: &operationv1.AsyncOperation{Id: "op-1"}}, nil
}

func (f *fakeCloudService) GetAsyncOperation(
	context.Context, *cloudservicev1.GetAsyncOperationRequest, ...grpc.CallOption,
) (*cloudservicev1.GetAsyncOperationResponse, error) {
	return &cloudservicev1.GetAsyncOperationResponse{AsyncOperation: &operationv1.AsyncOperation{
		Id: "op-1", State: operationv1.AsyncOperation_STATE_FULFILLED,
	}}, nil
}

func testUser(id string, projectAccesses map[string]*identityv1.ProjectAccess) *identityv1.User {
	return &identityv1.User{
		Id: id,
		Spec: &identityv1.UserSpec{
			Email: id + "@example.com",
			Access: &identityv1.Access{
				AccountAccess: &identityv1.AccountAccess{Role: identityv1.AccountAccess_ROLE_READ, CustomRoles: []string{"account-custom"}},
				NamespaceAccesses: map[string]*identityv1.NamespaceAccess{
					"other.a1b23": {Permission: identityv1.NamespaceAccess_PERMISSION_WRITE},
				},
				ProjectAccesses: projectAccesses,
			},
		},
	}
}

func testProject(t *testing.T) *v2.Resource {
	t.Helper()
	r, err := protoProjectToResource(&projectv1.Project{Id: testProjectID, Spec: &projectv1.ProjectSpec{DisplayName: "Payments"}})
	require.NoError(t, err)
	return r
}

func projectEntitlement(t *testing.T, role string) *v2.Entitlement {
	t.Helper()
	ents, _, err := newProjectBuilder(nil).Entitlements(t.Context(), testProject(t), rs.SyncOpAttrs{})
	require.NoError(t, err)
	for _, e := range ents {
		if e.GetSlug() == role {
			return e
		}
	}
	require.Failf(t, "no such entitlement", "role %s", role)
	return nil
}

func TestProjectList(t *testing.T) {
	t.Parallel()
	b := newProjectBuilder(&fakeCloudService{projects: []*projectv1.Project{
		{Id: testProjectID, Spec: &projectv1.ProjectSpec{DisplayName: "Payments"}},
		{Id: "project-2"},
	}})

	var names []string
	opts := rs.SyncOpAttrs{}
	for {
		resources, results, err := b.List(t.Context(), nil, opts)
		require.NoError(t, err)
		for _, r := range resources {
			names = append(names, r.GetId().GetResource()+"="+r.GetDisplayName())
		}
		if results == nil || results.NextPageToken == "" {
			break
		}
		opts.PageToken.Token = results.NextPageToken
	}
	assert.Equal(t, []string{"project-1=Payments", "project-2=project-2"}, names)
}

func TestProjectListWhenProjectsAreNotEnabled(t *testing.T) {
	t.Parallel()
	withoutProject := map[string]*namespacev1.Namespace{testNamespaceID: {Namespace: testNamespaceID}}
	withProject := map[string]*namespacev1.Namespace{testNamespaceID: {Namespace: testNamespaceID, ProjectId: testProjectID}}
	tt := []struct {
		name       string
		code       codes.Code
		namespaces map[string]*namespacev1.Namespace
		wantErr    bool
	}{
		{name: "unimplemented, namespaces have no project", code: codes.Unimplemented, namespaces: withoutProject},
		{name: "permission denied, namespaces have no project", code: codes.PermissionDenied, namespaces: withoutProject},
		{name: "permission denied, namespaces have a project", code: codes.PermissionDenied, namespaces: withProject, wantErr: true},
		{name: "no namespaces to tell from", code: codes.PermissionDenied, wantErr: true},
		{name: "transient error", code: codes.Unavailable, namespaces: withoutProject, wantErr: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := newProjectBuilder(&fakeCloudService{projectErr: status.Error(tc.code, "no projects"), namespaces: tc.namespaces})
			resources, results, err := b.List(t.Context(), nil, rs.SyncOpAttrs{})
			assert.Equal(t, tc.wantErr, err != nil)
			assert.Empty(t, resources)
			assert.Nil(t, results)
		})
	}
}

func TestNamespaceGrantsWithoutProject(t *testing.T) {
	t.Parallel()
	namespace := &namespacev1.Namespace{Namespace: testNamespaceID}
	ns, err := protoNamespaceToResource(namespace)
	require.NoError(t, err)
	b := newNamespaceBuilder(&fakeCloudService{namespaces: map[string]*namespacev1.Namespace{testNamespaceID: namespace}})
	grants, _, err := b.Grants(t.Context(), ns, rs.SyncOpAttrs{})
	require.NoError(t, err)
	assert.Empty(t, grants)
}

func TestProjectEntitlements(t *testing.T) {
	t.Parallel()
	ents, _, err := newProjectBuilder(nil).Entitlements(t.Context(), testProject(t), rs.SyncOpAttrs{})
	require.NoError(t, err)

	var ids []string
	for _, e := range ents {
		ids = append(ids, e.GetId())
		annos := annotations.Annotations(e.GetAnnotations())
		assert.Equal(t, e.GetSlug() == "developer", annos.Contains(&v2.EntitlementImmutable{}), e.GetSlug())
	}
	// Entitlement IDs are a stable contract with ConductorOne.
	assert.Equal(t, []string{
		"project:project-1:member",
		"project:project-1:list",
		"project:project-1:contribute",
		"project:project-1:developer",
		"project:project-1:read",
		"project:project-1:write",
		"project:project-1:admin",
	}, ids)
	assert.Equal(t, "Project Payments Read", projectEntitlement(t, "read").GetDisplayName())

	// The roles must be exactly those of the SDK, so that a new one is not missed.
	assert.Len(t, ids, len(identityv1.ProjectAccess_ProjectRole_name)-1)
}

func TestProjectGrants(t *testing.T) {
	t.Parallel()
	b := newProjectBuilder(&fakeCloudService{users: []*identityv1.User{
		testUser("reader", map[string]*identityv1.ProjectAccess{testProjectID: {Role: identityv1.ProjectAccess_PROJECT_ROLE_READ}}),
		testUser("none", nil),
		testUser("other", map[string]*identityv1.ProjectAccess{"project-2": {Role: identityv1.ProjectAccess_PROJECT_ROLE_ADMIN}}),
		testUser("custom", map[string]*identityv1.ProjectAccess{testProjectID: {CustomRoles: []string{"c"}}}),
		testUser("dev", map[string]*identityv1.ProjectAccess{testProjectID: {Role: identityv1.ProjectAccess_PROJECT_ROLE_DEVELOPER}}),
	}})

	immutable := map[string]bool{}
	opts := rs.SyncOpAttrs{}
	for {
		grants, results, err := b.Grants(t.Context(), testProject(t), opts)
		require.NoError(t, err)
		for _, g := range grants {
			annos := annotations.Annotations(g.GetAnnotations())
			immutable[g.GetId()] = annos.Contains(&v2.GrantImmutable{})
		}
		if results == nil || results.NextPageToken == "" {
			break
		}
		opts.PageToken.Token = results.NextPageToken
	}
	assert.Equal(t, map[string]bool{
		"project:project-1:read:user:reader":   false,
		"project:project-1:developer:user:dev": true,
	}, immutable)
}

func TestProjectGrant(t *testing.T) {
	t.Parallel()
	tt := []struct {
		name          string
		before        map[string]*identityv1.ProjectAccess
		role          string
		want          *identityv1.ProjectAccess
		alreadyExists bool
		wantErr       bool
	}{
		{name: "first role", role: "read", want: &identityv1.ProjectAccess{Role: identityv1.ProjectAccess_PROJECT_ROLE_READ}},
		{
			name:   "replaces role and keeps custom roles",
			before: map[string]*identityv1.ProjectAccess{testProjectID: {Role: identityv1.ProjectAccess_PROJECT_ROLE_READ, CustomRoles: []string{"c"}}},
			role:   "write",
			want:   &identityv1.ProjectAccess{Role: identityv1.ProjectAccess_PROJECT_ROLE_WRITE, CustomRoles: []string{"c"}},
		},
		{
			name:          "already granted",
			before:        map[string]*identityv1.ProjectAccess{testProjectID: {Role: identityv1.ProjectAccess_PROJECT_ROLE_READ}},
			role:          "read",
			want:          &identityv1.ProjectAccess{Role: identityv1.ProjectAccess_PROJECT_ROLE_READ},
			alreadyExists: true,
		},
		{name: "inherited role", role: "developer", wantErr: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := &fakeCloudService{users: []*identityv1.User{testUser(testUserID, tc.before)}}
			principal, err := protoUserToResource(fake.users[0])
			require.NoError(t, err)

			grants, annos, err := newProjectBuilder(fake).Grant(t.Context(), principal, projectEntitlement(t, tc.role))
			if tc.wantErr {
				require.Error(t, err)
				assert.Zero(t, fake.updates)
				return
			}
			require.NoError(t, err)
			require.Len(t, grants, 1)
			assert.Equal(t, "project:project-1:"+tc.role+":user:user-1", grants[0].GetId())
			assert.Equal(t, tc.alreadyExists, annos.Contains(&v2.GrantAlreadyExists{}))
			assert.Equal(t, tc.alreadyExists, fake.updates == 0)

			want := testUser(testUserID, map[string]*identityv1.ProjectAccess{testProjectID: tc.want})
			assert.True(t, proto.Equal(want.GetSpec(), fake.users[0].GetSpec()), "got %v", fake.users[0].GetSpec())
		})
	}
}

func TestProjectGrantRejectsNonUser(t *testing.T) {
	t.Parallel()
	principal := &v2.Resource{Id: &v2.ResourceId{ResourceType: serviceAccountResourceType.Id, Resource: "sa"}}
	_, _, err := newProjectBuilder(&fakeCloudService{}).Grant(t.Context(), principal, projectEntitlement(t, "read"))
	require.Error(t, err)
}

func TestProjectRevoke(t *testing.T) {
	t.Parallel()
	other := &identityv1.ProjectAccess{Role: identityv1.ProjectAccess_PROJECT_ROLE_ADMIN}
	tt := []struct {
		name           string
		userID         string
		before         *identityv1.ProjectAccess
		want           *identityv1.ProjectAccess
		alreadyRevoked bool
	}{
		{name: "removes role", userID: testUserID, before: &identityv1.ProjectAccess{Role: identityv1.ProjectAccess_PROJECT_ROLE_READ}},
		{
			name:   "keeps custom roles",
			userID: testUserID,
			before: &identityv1.ProjectAccess{Role: identityv1.ProjectAccess_PROJECT_ROLE_READ, CustomRoles: []string{"c"}},
			want:   &identityv1.ProjectAccess{CustomRoles: []string{"c"}},
		},
		{
			name:           "role was replaced",
			userID:         testUserID,
			before:         &identityv1.ProjectAccess{Role: identityv1.ProjectAccess_PROJECT_ROLE_WRITE},
			want:           &identityv1.ProjectAccess{Role: identityv1.ProjectAccess_PROJECT_ROLE_WRITE},
			alreadyRevoked: true,
		},
		{name: "user is gone", userID: "deleted", alreadyRevoked: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			before := map[string]*identityv1.ProjectAccess{"project-2": other}
			if tc.before != nil {
				before[testProjectID] = tc.before
			}
			want := map[string]*identityv1.ProjectAccess{"project-2": other}
			if tc.want != nil {
				want[testProjectID] = tc.want
			}
			fake := &fakeCloudService{users: []*identityv1.User{testUser(testUserID, before)}}
			g := grant.NewGrant(testProject(t), "read", &v2.ResourceId{ResourceType: userResourceType.Id, Resource: tc.userID})

			annos, err := newProjectBuilder(fake).Revoke(t.Context(), g)
			require.NoError(t, err)
			assert.Equal(t, tc.alreadyRevoked, annos.Contains(&v2.GrantAlreadyRevoked{}))
			assert.Equal(t, tc.alreadyRevoked, fake.updates == 0)
			assert.True(t, proto.Equal(testUser(testUserID, want).GetSpec(), fake.users[0].GetSpec()), "got %v", fake.users[0].GetSpec())
		})
	}
}

func TestNamespaceGrantsExpandProjectRoles(t *testing.T) {
	t.Parallel()
	ns, err := protoNamespaceToResource(&namespacev1.Namespace{Namespace: testNamespaceID})
	require.NoError(t, err)
	fake := &fakeCloudService{
		namespaces: map[string]*namespacev1.Namespace{testNamespaceID: {Namespace: testNamespaceID, ProjectId: testProjectID}},
		users:      []*identityv1.User{testUser("a", nil), testUser("b", nil)},
	}
	b := newNamespaceBuilder(fake)

	grants, results, err := b.Grants(t.Context(), ns, rs.SyncOpAttrs{})
	require.NoError(t, err)
	got := map[string][]string{}
	for _, g := range grants {
		expandable := &v2.GrantExpandable{}
		annos := annotations.Annotations(g.GetAnnotations())
		ok, err := annos.Pick(expandable)
		require.NoError(t, err)
		require.True(t, ok)
		assert.True(t, annos.Contains(&v2.GrantImmutable{}))
		got[g.GetId()] = expandable.GetEntitlementIds()
	}
	assert.Equal(t, map[string][]string{
		"namespace:orders.a1b23:admin:project:project-1": {"project:project-1:admin"},
		"namespace:orders.a1b23:write:project:project-1": {"project:project-1:write"},
		"namespace:orders.a1b23:read:project:project-1":  {"project:project-1:read"},
	}, got)

	// Only the first page carries them.
	require.NotNil(t, results)
	opts := rs.SyncOpAttrs{}
	opts.PageToken.Token = results.NextPageToken
	grants, _, err = b.Grants(t.Context(), ns, opts)
	require.NoError(t, err)
	assert.Empty(t, grants)

	// A namespace deleted during the sync is not an error.
	delete(fake.namespaces, testNamespaceID)
	grants, _, err = b.Grants(t.Context(), ns, rs.SyncOpAttrs{})
	require.NoError(t, err)
	assert.Empty(t, grants)
}

func TestAccountRoleChangesKeepOtherAccess(t *testing.T) {
	t.Parallel()
	access := map[string]*identityv1.ProjectAccess{testProjectID: {Role: identityv1.ProjectAccess_PROJECT_ROLE_READ}}
	fake := &fakeCloudService{users: []*identityv1.User{testUser(testUserID, access)}}
	b := newAccountBuilder(&client.Client{CloudServiceClient: fake})
	principal, err := protoUserToResource(fake.users[0])
	require.NoError(t, err)
	developer, err := protoAccountRoleToResource(identityv1.AccountAccess_ROLE_DEVELOPER, testAccountID)
	require.NoError(t, err)
	ents, _, err := b.Entitlements(t.Context(), developer, rs.SyncOpAttrs{})
	require.NoError(t, err)

	grants, _, err := b.Grant(t.Context(), principal, ents[0])
	require.NoError(t, err)
	want := testUser(testUserID, access)
	want.Spec.Access.AccountAccess.Role = identityv1.AccountAccess_ROLE_DEVELOPER
	assert.True(t, proto.Equal(want.GetSpec(), fake.users[0].GetSpec()), "after grant: %v", fake.users[0].GetSpec())

	_, err = b.Revoke(t.Context(), grants[0])
	require.NoError(t, err)
	want.Spec.Access.AccountAccess.Role = identityv1.AccountAccess_ROLE_READ
	assert.True(t, proto.Equal(want.GetSpec(), fake.users[0].GetSpec()), "after revoke: %v", fake.users[0].GetSpec())
}
