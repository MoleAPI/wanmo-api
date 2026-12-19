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
import type { TFunction } from 'i18next'
import { z } from 'zod'

export function getProviderInvoiceUrl(value: string): string | undefined {
  const url = URL.parse(value)
  if (
    url?.origin === 'https://pancake.waffo.ai' &&
    !url.username &&
    !url.password
  ) {
    return url.href
  }
}

export function parseInvoiceId(value: string): number | undefined {
  const id = Number(value)
  if (/^[1-9][0-9]*$/.test(value) && Number.isSafeInteger(id)) return id
}

export function getTopUpInvoiceDetailsSchema(t: TFunction) {
  const text = (limit: number) =>
    z
      .string()
      .trim()
      .refine((value) => [...value].length <= limit, {
        message: t('Maximum {{count}} characters', { count: limit }),
      })
      .refine((value) => !/\p{Cc}/u.test(value), {
        message: t(
          'A receipt field is too long or contains unsupported characters'
        ),
      })

  return z.object({
    name: text(120),
    email: z
      .string()
      .trim()
      .refine((value) => value === '' || z.email().safeParse(value).success, {
        message: t('Please enter a valid email address'),
      })
      .refine((value) => [...value].length <= 254, {
        message: t('Maximum {{count}} characters', { count: 254 }),
      }),
    company: text(160),
    tax_id: text(80),
    address: text(240),
    city: text(100),
    state: text(100),
    postal_code: text(32),
    country: text(100),
  })
}
