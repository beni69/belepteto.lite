package main

import (
	"errors"
	"testing"
)

func permissionOverride(value bool) *bool { return &value }

func TestCardPermissionRoleDefaultsAndPerUserOverrides(t *testing.T) {
	store := newTestStore(t)
	policy, err := store.GetCardPermissionPolicy()
	if err != nil {
		t.Fatalf("load default policy: %v", err)
	}
	if !policy.AdminCanCreateOwnCards || !policy.AdminCanManageOwnCards || !policy.AdminCanDeleteOwnCards ||
		!policy.UserCanCreateOwnCards || !policy.UserCanManageOwnCards || !policy.UserCanDeleteOwnCards || policy.MaxCardsPerUser != 0 {
		t.Fatalf("unexpected defaults: %+v", policy)
	}

	admin := &User{Email: "admin@example.com", PasswordHash: "hash", Admin: true, Active: true}
	user := &User{Email: "user@example.com", PasswordHash: "hash", Active: true}
	if err := store.CreateUser(admin); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	if err := store.CreateUser(user); err != nil {
		t.Fatalf("create regular user: %v", err)
	}

	policy.AdminCanCreateOwnCards = true
	policy.AdminCanManageOwnCards = false
	policy.AdminCanDeleteOwnCards = true
	policy.UserCanCreateOwnCards = false
	policy.UserCanManageOwnCards = true
	policy.UserCanDeleteOwnCards = false
	policy.MaxCardsPerUser = 3
	if err := store.SaveCardPermissionPolicy(policy); err != nil {
		t.Fatalf("save defaults: %v", err)
	}

	adminPermissions, err := store.CardSelfServicePermissions(admin.ID)
	if err != nil {
		t.Fatalf("load admin permissions: %v", err)
	}
	if !adminPermissions.CanCreateOwnCards || adminPermissions.CanManageOwnCards || !adminPermissions.CanDeleteOwnCards {
		t.Fatalf("admin did not receive the admin defaults: %+v", adminPermissions)
	}
	userPermissions, err := store.CardSelfServicePermissions(user.ID)
	if err != nil {
		t.Fatalf("load user permissions: %v", err)
	}
	if userPermissions.CanCreateOwnCards || !userPermissions.CanManageOwnCards || userPermissions.CanDeleteOwnCards {
		t.Fatalf("regular user did not receive the user defaults: %+v", userPermissions)
	}

	if err := store.SetUserCardPermissionOverrides(user.ID, permissionOverride(true), permissionOverride(false), permissionOverride(true)); err != nil {
		t.Fatalf("set per-user overrides: %v", err)
	}
	userPermissions, err = store.CardSelfServicePermissions(user.ID)
	if err != nil {
		t.Fatalf("load overridden user permissions: %v", err)
	}
	if !userPermissions.CanCreateOwnCards || userPermissions.CanManageOwnCards || !userPermissions.CanDeleteOwnCards {
		t.Fatalf("per-user overrides were not applied: %+v", userPermissions)
	}

	if err := store.SetUserCardPermissionOverrides(user.ID, nil, nil, nil); err != nil {
		t.Fatalf("clear per-user overrides: %v", err)
	}
	userPermissions, err = store.CardSelfServicePermissions(user.ID)
	if err != nil {
		t.Fatalf("reload inherited user permissions: %v", err)
	}
	if userPermissions.CanCreateOwnCards || !userPermissions.CanManageOwnCards || userPermissions.CanDeleteOwnCards {
		t.Fatalf("cleared overrides did not inherit role defaults: %+v", userPermissions)
	}
}

func TestCardPairingEnforcesSelfPermissionsAndActiveCardLimit(t *testing.T) {
	store := newTestStore(t)
	user := &User{Email: "user@example.com", PasswordHash: "hash", Active: true}
	if err := store.CreateUser(user); err != nil {
		t.Fatalf("create user: %v", err)
	}

	policy, err := store.GetCardPermissionPolicy()
	if err != nil {
		t.Fatalf("load default policy: %v", err)
	}
	policy.UserCanCreateOwnCards = false
	policy.MaxCardsPerUser = 2
	if err := store.SaveCardPermissionPolicy(policy); err != nil {
		t.Fatalf("save policy: %v", err)
	}
	if err := store.CreatePairedCard(user.ID, "aa:bb:cc:01", false); !errors.Is(err, ErrCardSelfServiceDisabled) {
		t.Fatalf("self-service create error = %v, want ErrCardSelfServiceDisabled", err)
	}
	if err := store.CreatePairedCard(user.ID, "aa:bb:cc:01", true); err != nil {
		t.Fatalf("admin-created card should bypass self-service permission: %v", err)
	}
	if err := store.CreatePairedCard(user.ID, "aa:bb:cc:02", true); err != nil {
		t.Fatalf("second admin-created card under limit: %v", err)
	}
	if err := store.SetUserCardPermissionOverrides(user.ID, permissionOverride(true), nil, nil); err != nil {
		t.Fatalf("allow self-service pairing override: %v", err)
	}
	if err := store.CreatePairedCard(user.ID, "aa:bb:cc:03", false); !errors.Is(err, ErrCardLimitReached) {
		t.Fatalf("self-service pairing over limit error = %v, want ErrCardLimitReached", err)
	}
	if err := store.CreatePairedCard(user.ID, "aa:bb:cc:04", true); !errors.Is(err, ErrCardLimitReached) {
		t.Fatalf("admin pairing over limit error = %v, want ErrCardLimitReached", err)
	}

	policy.MaxCardsPerUser = 1
	if err := store.SaveCardPermissionPolicy(policy); err != nil {
		t.Fatalf("lower card limit: %v", err)
	}
	permissions, err := store.CardSelfServicePermissions(user.ID)
	if err != nil {
		t.Fatalf("load over-limit permissions: %v", err)
	}
	if !permissions.OverLimit || permissions.ActiveCardCount != 2 {
		t.Fatalf("lowering the limit should flag, not alter, existing cards: %+v", permissions)
	}
	cards, err := store.CardsByUser(user.ID)
	if err != nil || len(cards) != 2 || !cards[0].Active || !cards[1].Active {
		t.Fatalf("existing cards changed after lowering limit: cards=%+v err=%v", cards, err)
	}
	if err := store.CreatePairedCard(user.ID, "aa:bb:cc:05", true); !errors.Is(err, ErrCardLimitReached) {
		t.Fatalf("pair over lowered limit error = %v, want ErrCardLimitReached", err)
	}

	if err := store.DeleteUserCard(user.ID, cards[0].ID); err != nil {
		t.Fatalf("admin cleanup of one excess card: %v", err)
	}
	if err := store.DeleteUserCard(user.ID, cards[1].ID); err != nil {
		t.Fatalf("admin cleanup below limit: %v", err)
	}
	if err := store.CreatePairedCard(user.ID, "aa:bb:cc:05", false); err != nil {
		t.Fatalf("self-service pairing after manual cleanup: %v", err)
	}
}
