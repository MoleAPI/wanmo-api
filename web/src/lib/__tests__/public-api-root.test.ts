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
import { describe, expect, it } from 'vitest'

import {
  DEFAULT_DOCS_HREF,
  openaiCompatibleBaseUrl,
  resolveDocsHref,
  resolvePublicApiRoot,
  resolveSiteOrigin,
} from '@/lib/public-api-root'

describe('resolvePublicApiRoot', () => {
  it('uses the first usable api_info URL before server_address', () => {
    expect(
      resolvePublicApiRoot({
        server_address: 'https://console.example.com',
        api_info: [
          { route: 'blank', url: '   ' },
          { route: 'Global', url: 'https://api.example.com/v1/' },
          { route: 'Asia', url: 'https://asia.example.com' },
        ],
      })
    ).toBe('https://api.example.com/v1')
  })

  it('skips api_info when the list is disabled and uses server_address', () => {
    expect(
      resolvePublicApiRoot({
        api_info_enabled: false,
        api_info: [{ url: 'https://hidden.example.com' }],
        server_address: 'https://gateway.example.com/proxy/',
      })
    ).toBe('https://gateway.example.com/proxy')
  })

  it('falls back to the current origin when no public address is configured', () => {
    expect(resolvePublicApiRoot({ api_info: [] })).toBe(window.location.origin)
  })
})

describe('resolveSiteOrigin', () => {
  it('keeps the console server_address even when api_info is set', () => {
    expect(
      resolveSiteOrigin({
        server_address: 'https://console.example.com/',
        api_info: [{ url: 'https://api.example.com' }],
      })
    ).toBe('https://console.example.com')
  })
})

describe('resolveDocsHref', () => {
  it('keeps a custom docs link and falls back to the marketing docs URL', () => {
    expect(resolveDocsHref({ docs_link: 'https://docs.example.com/guide' })).toBe(
      'https://docs.example.com/guide'
    )
    expect(resolveDocsHref({})).toBe(DEFAULT_DOCS_HREF)
  })
})

describe('openaiCompatibleBaseUrl', () => {
  it('does not duplicate /v1 when the API root already has it', () => {
    expect(openaiCompatibleBaseUrl('https://api.example.com/v1/')).toBe(
      'https://api.example.com/v1'
    )
    expect(openaiCompatibleBaseUrl('https://api.example.com')).toBe(
      'https://api.example.com/v1'
    )
  })
})
