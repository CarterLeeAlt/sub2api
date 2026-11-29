import { describe, expect, it } from 'vitest'
import zhAdminAccounts from '../locales/zh/admin/accounts'

describe('OpenAI quota reset button labels', () => {
  it('keeps the existing Chinese action names unchanged', () => {
    expect(zhAdminAccounts.accounts.usageWindow.activeQuery).toBe('查询')
    expect(zhAdminAccounts.accounts.openaiQuotaReset.count).toBe('次数')
    expect(zhAdminAccounts.accounts.openaiQuotaReset.reset).toBe('重置')
  })

})
