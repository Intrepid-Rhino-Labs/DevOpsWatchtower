// What the collector's single sign-on redirects report, by the code in ?sso=, worded with the provider's
// name. An unknown code says nothing.
export function ssoMessage(code, name) {
  const n = name || 'The sign-in provider'
  return {
    unavailable: `${n} did not answer. Sign in with a passkey or an emailed link.`,
    refused: `${n} did not sign you in.`,
    invalid: `${n}'s answer could not be checked. Try again, or use a passkey.`,
    second_factor: `${n} sign-in needs a second factor there. Sign in to ${n} with one, or use a passkey here.`,
    unlinked: `No account here is linked to that ${n} sign-in. Sign in with a passkey or an emailed link, then link it in Settings.`,
    member: 'You are not a member of this organization.',
    state: 'That sign-in expired or came from another browser. Try again.',
    taken: `That ${n} sign-in is linked to another person here.`,
    linked: `Linked to ${n}. Signing in there signs you in here.`,
  }[code] ?? ''
}

// safeNext keeps a return path on this collector, as the server does.
export function safeNext(next) {
  return typeof next === 'string' && next.startsWith('/') && !next.startsWith('//') && !next.startsWith('/\\') ? next : '/'
}
