package model

import (
	"testing"
	"time"
)

func TestGiftStatusActivatedPriorityOverRevoked(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	future := now.Add(24 * time.Hour).Format(time.RFC3339)
	past := now.Add(-24 * time.Hour).Format(time.RFC3339)

	cases := []struct {
		name string
		inv  Invite
		want string
	}{
		{
			name: "activated state beats revoked flag",
			inv: Invite{
				Code:       "g1",
				Grant:      InviteGrantGift,
				Revoked:    true,
				GiftState:  GiftStateActivated,
				ExpiresAt:  future,
				GiftNumber: 1,
			},
			want: GiftStatusActivated,
		},
		{
			name: "activated recipient beats revoked state and flag",
			inv: Invite{
				Code:          "g2",
				Grant:         InviteGrantGift,
				Revoked:       true,
				GiftState:     GiftStateRevoked,
				GiftRecipient: 1000000001,
				ExpiresAt:     past,
			},
			want: GiftStatusActivated,
		},
		{
			name: "activated timestamp beats revoked",
			inv: Invite{
				Code:            "g3",
				Grant:           InviteGrantGift,
				Revoked:         true,
				GiftActivatedAt: now.Format(time.RFC3339),
			},
			want: GiftStatusActivated,
		},
		{
			name: "used > 0 beats revoked",
			inv: Invite{
				Code:    "g4",
				Grant:   InviteGrantGift,
				Revoked: true,
				Used:    1,
			},
			want: GiftStatusActivated,
		},
		{
			name: "revoked unactivated gift",
			inv: Invite{
				Code:      "g5",
				Grant:     InviteGrantGift,
				Revoked:   true,
				GiftState: GiftStateRevoked,
				ExpiresAt: future,
			},
			want: GiftStatusRevoked,
		},
		{
			name: "expired unactivated gift",
			inv: Invite{
				Code:      "g6",
				Grant:     InviteGrantGift,
				GiftState: GiftStateAvailable,
				ExpiresAt: past,
			},
			want: GiftStatusExpired,
		},
		{
			name: "available gift",
			inv: Invite{
				Code:      "g7",
				Grant:     InviteGrantGift,
				GiftState: GiftStateAvailable,
				ExpiresAt: future,
			},
			want: GiftStatusAvailable,
		},
		{
			name: "non-gift is invalid",
			inv: Invite{
				Code:  "plain",
				Grant: InviteGrantAccess,
			},
			want: GiftStatusInvalid,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.inv.GiftStatus(now); got != tc.want {
				t.Fatalf("GiftStatus() = %q, want %q", got, tc.want)
			}
		})
	}
}
