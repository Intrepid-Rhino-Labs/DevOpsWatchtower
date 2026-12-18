// Fetch helpers for the collector API. Same-origin fetches carry the Origin header that the collector
// checks on every request that changes state.

export class HttpError extends Error {
  constructor(status, message) {
    super(message)
    this.status = status
  }
}

export async function api(path, { method = 'GET', body } = {}) {
  const res = await fetch(path, {
    method,
    credentials: 'same-origin',
    headers: body === undefined ? {} : { 'Content-Type': 'application/json' },
    body: body === undefined ? undefined : typeof body === 'string' ? body : JSON.stringify(body),
  })
  const text = await res.text()
  if (!res.ok) throw new HttpError(res.status, text.trim() || res.statusText)
  return text ? JSON.parse(text) : null
}

const toB64url = (buf) => btoa(String.fromCharCode(...new Uint8Array(buf))).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')
const fromB64url = (s) => Uint8Array.from(atob(s.replace(/-/g, '+').replace(/_/g, '/') + '==='.slice((s.length + 3) % 4)), (c) => c.charCodeAt(0))

function credentialJSON(cred) {
  const r = cred.response
  const response = { clientDataJSON: toB64url(r.clientDataJSON) }
  if (r.attestationObject) response.attestationObject = toB64url(r.attestationObject)
  if (r.authenticatorData) response.authenticatorData = toB64url(r.authenticatorData)
  if (r.signature) response.signature = toB64url(r.signature)
  if (r.userHandle) response.userHandle = toB64url(r.userHandle)
  if (r.getTransports) response.transports = r.getTransports()
  return { id: cred.id, rawId: toB64url(cred.rawId), type: cred.type, response, clientExtensionResults: cred.getClientExtensionResults() }
}

export async function addPasskey() {
  const { publicKey } = await api('/api/v1/auth/passkey/register/begin', { method: 'POST' })
  publicKey.challenge = fromB64url(publicKey.challenge)
  publicKey.user.id = fromB64url(publicKey.user.id)
  for (const c of publicKey.excludeCredentials ?? []) c.id = fromB64url(c.id)
  const cred = await navigator.credentials.create({ publicKey })
  return api('/api/v1/auth/passkey/register/finish', { method: 'POST', body: credentialJSON(cred) })
}

export async function signInWithPasskey() {
  const { publicKey } = await api('/api/v1/auth/passkey/login/begin', { method: 'POST' })
  publicKey.challenge = fromB64url(publicKey.challenge)
  for (const c of publicKey.allowCredentials ?? []) c.id = fromB64url(c.id)
  const cred = await navigator.credentials.get({ publicKey })
  return api('/api/v1/auth/passkey/login/finish', { method: 'POST', body: credentialJSON(cred) })
}

// Formatting moved to lib/format.js; these stay exported here for older imports.
export { formatBytes, formatAgo } from './lib/format.js'
