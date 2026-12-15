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
import {
  createDecipheriv,
  generateKeyPairSync,
  privateDecrypt,
  webcrypto,
} from 'node:crypto'

import { afterEach, beforeEach, expect, it, vi } from 'vitest'

import { api } from '@/lib/api'

import {
  clearPasswordEncryptionCache,
  encryptPassword,
} from '../password-encryption'

const { publicKey, privateKey } = generateKeyPairSync('rsa', {
  modulusLength: 2048,
})
const kid = 'test-encryption-key'
const pem = publicKey.export({ type: 'spki', format: 'pem' })

beforeEach(() => {
  vi.stubGlobal('isSecureContext', true)
  vi.stubGlobal('crypto', webcrypto)
})

afterEach(() => {
  clearPasswordEncryptionCache()
  vi.unstubAllGlobals()
})

it.each([
  ['é'.repeat(95), false],
  [`${'é'.repeat(95)}a`, true],
  ['🔒'.repeat(128), true],
])(
  'round-trips a password through the expected encryption format',
  async (password, hybrid) => {
    const getKey = vi.spyOn(api, 'get').mockResolvedValue({
      data: { success: true, data: { kid, public_key: pem } },
    })

    const encrypted = await encryptPassword(password)
    expect(getKey).toHaveBeenCalledWith('/api/user/login/encryption-key')
    expect(encrypted.encryption_key_id).toBe(kid)
    const parts = encrypted.password_encrypted.split('.')

    if (!hybrid) {
      expect(parts).toHaveLength(1)
      const plaintext = privateDecrypt(
        { key: privateKey, oaepHash: 'sha256' },
        Buffer.from(parts[0], 'base64')
      )
      expect(plaintext.toString('utf8')).toBe(password)
      return
    }

    expect(parts).toHaveLength(4)
    const [version, wrappedKey, nonce, ciphertext] = parts
    expect(version).toBe('v2')
    const key = privateDecrypt(
      {
        key: privateKey,
        oaepHash: 'sha256',
        oaepLabel: Buffer.from('password-v2'),
      },
      Buffer.from(wrappedKey, 'base64')
    )
    const encryptedBytes = Buffer.from(ciphertext, 'base64')
    const decipher = createDecipheriv(
      'aes-256-gcm',
      key,
      Buffer.from(nonce, 'base64')
    )
    decipher.setAAD(Buffer.from(`password-v2:${kid}`))
    decipher.setAuthTag(encryptedBytes.subarray(-16))
    expect(
      Buffer.concat([
        decipher.update(encryptedBytes.subarray(0, -16)),
        decipher.final(),
      ]).toString('utf8')
    ).toBe(password)
  }
)

it('rejects an invalid public key and fetches a fresh key on retry', async () => {
  const getKey = vi
    .spyOn(api, 'get')
    .mockResolvedValueOnce({
      data: { success: true, data: { kid, public_key: 'aW52YWxpZA==' } },
    })
    .mockResolvedValueOnce({
      data: { success: true, data: { kid, public_key: pem } },
    })

  await expect(encryptPassword('test-password')).rejects.toThrow('Login failed')
  await expect(encryptPassword('test-password')).resolves.toMatchObject({
    encryption_key_id: kid,
  })
  expect(getKey).toHaveBeenCalledTimes(2)
})

it.each([
  ['isSecureContext', false],
  ['crypto', undefined],
])(
  'fails before fetching a key when %s is unavailable',
  async (name, value) => {
    vi.stubGlobal(name, value)
    const getKey = vi.spyOn(api, 'get')

    await expect(encryptPassword('test-password')).rejects.toThrow(
      'Password encryption requires HTTPS and a browser that supports Web Crypto.'
    )
    expect(getKey).not.toHaveBeenCalled()
  }
)
