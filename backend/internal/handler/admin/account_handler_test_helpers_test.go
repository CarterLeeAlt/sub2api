package admin

import "github.com/Wei-Shaw/sub2api/internal/service"

// newTestAccountHandler builds the common admin-only fixture. Tests that exercise
// other dependencies attach them explicitly or use NewAccountHandler directly.
func newTestAccountHandler(adminService service.AdminService) *AccountHandler {
	return NewAccountHandler(adminService, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
}
