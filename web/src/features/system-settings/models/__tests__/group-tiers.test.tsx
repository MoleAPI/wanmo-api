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
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, fireEvent, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, test, vi } from 'vitest'

import { api } from '@/lib/api'

import { GROUP_TIERS_OPTION, GroupTiersCard } from '../group-tiers-card'

afterEach(cleanup)

function renderEditor() {
  render(
    <QueryClientProvider client={new QueryClient()}>
      <GroupTiersCard value='{"standard":{"tier":"default","allow_default_ratio_override":true}}' />
    </QueryClientProvider>
  )
  return screen.getByRole('textbox', { name: 'Group Tiers' })
}

test('rejects an invalid tier and identifies the field without saving', async () => {
  const save = vi.spyOn(api, 'put')
  const editor = renderEditor()
  fireEvent.input(editor, {
    target: { value: '{"standard":{"tier":"unknown"}}' },
  })
  await userEvent.click(screen.getByRole('button', { name: 'Save' }))
  expect(await screen.findByRole('alert')).toHaveTextContent('standard.tier')
  expect(editor).toHaveAttribute('aria-invalid', 'true')
  expect(save).not.toHaveBeenCalled()
})

test('preserves the draft when the server rejects a group ratio, then saves the corrected registry', async () => {
  const save = vi
    .spyOn(api, 'put')
    .mockResolvedValueOnce({
      data: { success: false, message: 'The free group must have ratio 0.' },
    })
    .mockResolvedValueOnce({ data: { success: true } })
  const editor = renderEditor()
  const free =
    '{"standard":{"tier":"default","allow_default_ratio_override":true},"promo":{"tier":"free","display_order":4,"public":true,"ims_managed":true,"description":"Offer"}}'
  fireEvent.input(editor, { target: { value: free } })
  const button = screen.getByRole('button', { name: 'Save' })
  await userEvent.click(button)
  expect(await screen.findByRole('alert')).toHaveTextContent(
    'The free group must have ratio 0.'
  )
  expect(editor).toHaveValue(free)
  const corrected = free.replace('"free"', '"custom"')
  fireEvent.input(editor, { target: { value: corrected } })
  await userEvent.click(button)
  expect(save).toHaveBeenLastCalledWith('/api/option/', {
    key: GROUP_TIERS_OPTION,
    value: corrected,
  })
  expect(screen.queryByRole('alert')).not.toBeInTheDocument()
})
