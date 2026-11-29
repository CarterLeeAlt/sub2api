package service

import (
	"github.com/Wei-Shaw/sub2api/internal/domain"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

// ValidateAccountPlatform also guards persisted accounts read after an upgrade.
// Protocol compatibility never grants an unregistered platform gateway access.
func ValidateAccountPlatform(platform string) error {
	if !domain.IsConcretePlatform(platform) {
		return infraerrors.BadRequest("INVALID_ACCOUNT_PLATFORM", "account platform is not supported")
	}
	return nil
}

// ValidateAccountPlatformAndType is shared by account creation and data import.
func ValidateAccountPlatformAndType(platform, accountType string) error {
	if err := ValidateAccountPlatform(platform); err != nil {
		return err
	}
	switch accountType {
	case AccountTypeOAuth, AccountTypeSetupToken, AccountTypeAPIKey, AccountTypeUpstream, AccountTypeBedrock, AccountTypeServiceAccount:
		return nil
	default:
		return infraerrors.BadRequest("INVALID_ACCOUNT_TYPE", "account type is not supported")
	}
}

func ValidateGroupPlatform(platform string) error {
	if !domain.IsGroupPlatform(platform) {
		return infraerrors.BadRequest("INVALID_GROUP_PLATFORM", "group platform is not supported")
	}
	return nil
}
