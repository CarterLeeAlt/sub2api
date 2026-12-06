const subscriptionSourceAccuracy = {
  subscriptions_active_until: 'exact',
  entitlement_renews_at: 'likely',
  entitlement_expires_at: 'approximate',
  id_token_active_until: 'reference',
  unknown: 'approximate'
} as const

type SubscriptionSource = keyof typeof subscriptionSourceAccuracy

export function normalizeSubscriptionSource(source: string | undefined): SubscriptionSource {
  return source && Object.prototype.hasOwnProperty.call(subscriptionSourceAccuracy, source)
    ? source as SubscriptionSource
    : 'unknown'
}

export function getSubscriptionAccuracy(
  source: SubscriptionSource,
  expiresAt: number | null,
  checkedAt: number | null,
  checkStatus: string | undefined,
  now: number
) {
  const failed = checkStatus === 'failed' || checkStatus === 'cf_blocked' || checkStatus === 'rate_limited'
  if (
    expiresAt !== null &&
    expiresAt < now &&
    (failed || (checkStatus !== 'deactivated' && (checkedAt === null || checkedAt < expiresAt)))
  ) {
    return 'needsCheck'
  }
  return subscriptionSourceAccuracy[source]
}

export function normalizeWorkspaceRole(role: string): 'owner' | 'admin' | 'member' | 'unknown' {
  switch (role.trim().toLowerCase()) {
    case 'owner':
    case 'account-owner':
      return 'owner'
    case 'admin':
    case 'account-admin':
      return 'admin'
    case 'member':
    case 'account-member':
    case 'standard-user':
      return 'member'
    default:
      return 'unknown'
  }
}
