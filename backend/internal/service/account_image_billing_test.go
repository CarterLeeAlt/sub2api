//go:build unit

package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/DATA-DOG/go-sqlmock"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/stretchr/testify/require"
)

func TestAccountImageBillingMode(t *testing.T) {
	require.Equal(t, OpenAIImageBillingModeInherit, (*Account)(nil).GetOpenAIImageBillingMode())
	for _, platform := range []string{PlatformOpenAI, PlatformAnthropic} {
		for _, value := range []any{nil, "", "inherit", "per_image", "token", "invalid", true, 1} {
			t.Run(fmt.Sprintf("%s/%v", platform, value), func(t *testing.T) {
				extra := map[string]any{openAIImageBillingModeKey: value}
				account := &Account{Platform: platform, Extra: extra}
				want := OpenAIImageBillingModeInherit
				if mode, ok := value.(string); ok && platform == PlatformOpenAI && (mode == "per_image" || mode == "token") {
					want = OpenAIImageBillingMode(mode)
				}
				require.Equal(t, want, account.GetOpenAIImageBillingMode())
				err := ValidateOpenAIImageBillingModeExtra(platform, extra)
				valid := platform == PlatformOpenAI && (value == nil || value == "" || value == "inherit" || value == "per_image" || value == "token")
				if valid {
					require.NoError(t, err)
				} else {
					require.Equal(t, http.StatusBadRequest, infraerrors.Code(err))
					require.Equal(t, "OPENAI_IMAGE_BILLING_MODE_INVALID", infraerrors.Reason(err))
				}
			})
		}
		require.NoError(t, ValidateOpenAIImageBillingModeExtra(platform, nil))
	}
}

func TestAdminAccountImageBillingPersistence(t *testing.T) {
	for _, accountType := range []string{AccountTypeOAuth, AccountTypeSetupToken, AccountTypeAPIKey} {
		for _, value := range []any{nil, "", "inherit", "per_image", "token"} {
			t.Run(fmt.Sprintf("%s/%v", accountType, value), func(t *testing.T) {
				repo := &longContextBillingRepoStub{}
				svc := &adminServiceImpl{accountRepo: repo}
				extra := map[string]any{openAIImageBillingModeKey: value}
				created, err := svc.CreateAccount(t.Context(), &CreateAccountInput{
					Name: "image", Platform: PlatformOpenAI, Type: accountType, Extra: extra,
					SkipDefaultGroupBind: true, SkipAutomaticPrivacySetup: true,
				})
				require.NoError(t, err)
				if value == "per_image" || value == "token" {
					require.Equal(t, value, created.Extra[openAIImageBillingModeKey])
				} else {
					require.NotContains(t, created.Extra, openAIImageBillingModeKey)
				}
				require.Equal(t, value, extra[openAIImageBillingModeKey], "normalization must not mutate caller input")
				created.Extra[openAIImageBillingModeKey] = "token"
				updated, err := svc.UpdateAccount(t.Context(), created.ID, &UpdateAccountInput{Extra: map[string]any{"note": "kept"}})
				require.NoError(t, err)
				require.Equal(t, "token", updated.Extra[openAIImageBillingModeKey])
				updated, err = svc.UpdateAccount(t.Context(), created.ID, &UpdateAccountInput{Extra: extra})
				require.NoError(t, err)
				if value == "per_image" || value == "token" {
					require.Equal(t, value, updated.Extra[openAIImageBillingModeKey])
				} else {
					require.NotContains(t, updated.Extra, openAIImageBillingModeKey)
				}
			})
		}
	}
}

type imageBillingAccountRepoStub struct {
	longContextBillingRepoStub
	bulkTx    *dbent.Tx
	updateTx  *dbent.Tx
	updateErr error
}

func (r *imageBillingAccountRepoStub) BulkUpdate(ctx context.Context, _ []int64, updates AccountBulkUpdate) (int64, error) {
	r.bulkUpdateCalls++
	r.bulkTx = dbent.TxFromContext(ctx)
	r.account.Extra = mergeMap(r.account.Extra, updates.Extra)
	return 1, nil
}

func (r *imageBillingAccountRepoStub) Update(ctx context.Context, account *Account) error {
	r.updateTx = dbent.TxFromContext(ctx)
	if r.updateErr != nil {
		return r.updateErr
	}
	return r.longContextBillingRepoStub.Update(ctx, account)
}

func (r *imageBillingAccountRepoStub) UpdateExtra(_ context.Context, _ int64, updates map[string]any) error {
	r.updateExtraCalls++
	r.account.Extra = mergeMap(r.account.Extra, updates)
	return nil
}

func TestAdminAccountImageBillingBulkAndExtra(t *testing.T) {
	for _, bulk := range []bool{false, true} {
		for _, value := range []any{nil, "", "inherit", "per_image", "token", false, "invalid"} {
			t.Run(fmt.Sprintf("bulk=%t/%v", bulk, value), func(t *testing.T) {
				repo := &imageBillingAccountRepoStub{longContextBillingRepoStub: longContextBillingRepoStub{account: &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
					Extra: map[string]any{openAIImageBillingModeKey: "token", "preserve": true}}}}
				svc := &adminServiceImpl{accountRepo: repo}
				extra := map[string]any{openAIImageBillingModeKey: value}
				var err error
				if bulk {
					var result *BulkUpdateAccountsResult
					result, err = svc.BulkUpdateAccounts(t.Context(), &BulkUpdateAccountsInput{AccountIDs: []int64{1}, Extra: extra})
					if err == nil {
						require.Equal(t, 1, result.Success)
						require.Empty(t, result.FailedIDs)
					}
				} else {
					err = svc.UpdateAccountExtra(t.Context(), 1, extra)
				}
				if value == false || value == "invalid" {
					require.Equal(t, http.StatusBadRequest, infraerrors.Code(err))
					require.Zero(t, repo.bulkUpdateCalls+repo.updateExtraCalls)
					return
				}
				require.NoError(t, err)
				require.Equal(t, true, repo.account.Extra["preserve"])
				if value == "token" || value == "per_image" {
					require.Equal(t, value, repo.account.Extra[openAIImageBillingModeKey])
				} else {
					require.NotContains(t, repo.account.Extra, openAIImageBillingModeKey)
				}
			})
		}
	}
	for _, target := range []*Account{
		{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth},
		{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeSetupToken},
		{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey},
		{ID: 1, Platform: PlatformGrok, Type: AccountTypeAPIKey},
		{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeServiceAccount},
	} {
		repo := &longContextBillingRepoStub{account: target}
		_, err := (&adminServiceImpl{accountRepo: repo}).BulkUpdateAccounts(t.Context(), &BulkUpdateAccountsInput{AccountIDs: []int64{1}, Extra: map[string]any{openAIImageBillingModeKey: "token"}})
		if target.Platform == PlatformOpenAI && supportsOpenAILongContextBilling(target.Type) {
			require.NoError(t, err)
			require.Equal(t, 1, repo.bulkUpdateCalls)
		} else {
			require.Error(t, err)
			require.Zero(t, repo.bulkUpdateCalls)
		}
	}
}

func TestAdminAccountImageBillingBulkClearTransaction(t *testing.T) {
	for _, mode := range []string{"commit", "outer_transaction", "begin_failure", "write_failure", "commit_failure"} {
		t.Run(mode, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { mock.ExpectClose(); require.NoError(t, db.Close()) }()
			client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
			repo := &imageBillingAccountRepoStub{longContextBillingRepoStub: longContextBillingRepoStub{account: &Account{
				ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Extra: map[string]any{openAIImageBillingModeKey: "token"},
			}}}
			ctx := t.Context()
			var outer *dbent.Tx
			begin := mock.ExpectBegin()
			switch mode {
			case "begin_failure":
				begin.WillReturnError(errors.New("begin failed"))
			case "outer_transaction":
				outer, err = client.Tx(ctx)
				require.NoError(t, err)
				ctx = dbent.NewTxContext(ctx, outer)
			case "write_failure":
				repo.updateErr = errors.New("account update failed")
				mock.ExpectRollback()
			case "commit_failure":
				mock.ExpectCommit().WillReturnError(errors.New("commit failed"))
			default:
				mock.ExpectCommit()
			}
			result, err := (&adminServiceImpl{accountRepo: repo, entClient: client}).BulkUpdateAccounts(ctx, &BulkUpdateAccountsInput{
				AccountIDs: []int64{1}, Extra: map[string]any{openAIImageBillingModeKey: "inherit"},
			})
			require.NoError(t, err)
			if mode == "begin_failure" {
				require.Zero(t, repo.bulkUpdateCalls)
			} else {
				require.NotNil(t, repo.bulkTx)
				require.Same(t, repo.bulkTx, repo.updateTx, "merge and key removal share one account transaction")
			}
			if mode == "begin_failure" || mode == "write_failure" || mode == "commit_failure" {
				require.Equal(t, []int64{1}, result.FailedIDs)
				require.Zero(t, result.Success)
			} else {
				require.Equal(t, []int64{1}, result.SuccessIDs)
				require.NotContains(t, repo.account.Extra, openAIImageBillingModeKey)
			}
			if outer != nil {
				mock.ExpectCommit()
				require.NoError(t, outer.Commit())
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestCRSImageBillingModeMerge(t *testing.T) {
	existing := map[string]any{openAIImageBillingModeKey: "token"}
	for _, updates := range []map[string]any{nil, {openAIImageBillingModeKey: "inherit"}, {openAIImageBillingModeKey: "per_image"}, {openAIImageBillingModeKey: false}} {
		got, err := mergeCRSOpenAILongContextBillingExtra(existing, updates)
		switch updates[openAIImageBillingModeKey] {
		case false:
			require.Error(t, err)
		case "inherit":
			require.NoError(t, err)
			require.NotContains(t, got, openAIImageBillingModeKey)
		case "per_image":
			require.NoError(t, err)
			require.Equal(t, "per_image", got[openAIImageBillingModeKey])
		default:
			require.NoError(t, err)
			require.Equal(t, "token", got[openAIImageBillingModeKey])
		}
	}
}
