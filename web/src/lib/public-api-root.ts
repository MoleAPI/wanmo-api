/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/

export const DEFAULT_DOCS_HREF = 'https://wanmo.ai/en/docs'

type StatusLike = Record<string, unknown> | null | undefined

function asRecord(value: unknown): Record<string, unknown> | undefined {
  if (value && typeof value === 'object' && !Array.isArray(value)) {
    return value as Record<string, unknown>
  }
  return undefined
}

function trimHttpUrl(value: unknown): string {
  if (typeof value !== 'string') return ''
  const trimmed = value.trim()
  if (!trimmed) return ''
  if (!/^https?:\/\//i.test(trimmed)) return ''
  return trimmed.replace(/\/+$/, '')
}

function statusRecord(status: StatusLike): Record<string, unknown> | undefined {
  const root = asRecord(status)
  if (!root) return undefined
  return asRecord(root.data) ?? root
}

function apiInfoEntries(status: StatusLike): unknown[] {
  const record = statusRecord(status)
  if (!record) return []
  if (record.api_info_enabled === false) return []
  const entries = record.api_info
  return Array.isArray(entries) ? entries : []
}

function firstConfiguredApiRoot(status: StatusLike): string {
  for (const entry of apiInfoEntries(status)) {
    const item = asRecord(entry)
    const url = trimHttpUrl(item?.url)
    if (url) return url
  }
  return ''
}

function configuredServerAddress(status: StatusLike): string {
  const record = statusRecord(status)
  if (!record) return ''
  return (
    trimHttpUrl(record.server_address) || trimHttpUrl(record.serverAddress)
  )
}

function currentOrigin(): string {
  if (typeof window === 'undefined') return ''
  return window.location.origin
}

/** Console/site origin used for OAuth callbacks and similar site URLs. */
export function resolveSiteOrigin(status: StatusLike): string {
  return configuredServerAddress(status) || currentOrigin()
}

/**
 * Public inference API root shown to users.
 * Prefer the first usable api_info URL, then server_address, then the current origin.
 */
export function resolvePublicApiRoot(status: StatusLike): string {
  return (
    firstConfiguredApiRoot(status) ||
    resolveSiteOrigin(status)
  )
}

export function resolveDocsHref(status: StatusLike): string {
  const record = statusRecord(status)
  const configured =
    typeof record?.docs_link === 'string' ? record.docs_link.trim() : ''
  return configured || DEFAULT_DOCS_HREF
}

/** OpenAI SDK base URL: keep an existing /v1 suffix, otherwise append it. */
export function openaiCompatibleBaseUrl(apiRoot: string): string {
  const root = apiRoot.replace(/\/+$/, '')
  if (!root) return '/v1'
  if (/\/v1$/i.test(root)) return root
  return `${root}/v1`
}
