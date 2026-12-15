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
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it, vi } from 'vitest'

import { api } from '@/lib/api'

import { TopUpInvoicePage } from '../components/top-up-invoice'

const initialDetails = {
  name: 'Alice',
  email: 'alice@example.test',
  company: '',
  tax_id: '',
  address: '',
  city: '',
  state: '',
  postal_code: '',
  country: '',
}

function openInvoice(id = '12') {
  const client = new QueryClient()
  const root = createRootRoute()
  const invoice = createRoute({
    getParentRoute: () => root,
    path: '/invoice/$invoiceId',
    component: () => <TopUpInvoicePage invoiceId={id} />,
  })
  const wallet = createRoute({ getParentRoute: () => root, path: '/wallet' })
  const router = createRouter({
    routeTree: root.addChildren([invoice, wallet]),
    history: createMemoryHistory({ initialEntries: [`/invoice/${id}`] }),
  })
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  )
  return userEvent.setup()
}

afterEach(() => {
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

it('validates receipt fields, then saves and displays the updated customer details', async () => {
  let details = initialDetails
  vi.spyOn(api, 'get').mockImplementation(async () => ({
    data: {
      success: true,
      data: {
        invoice_no: 'WU-12',
        can_edit: true,
        invoice_details: details,
        customer_company: details.company,
      },
    },
  }))
  const put = vi.spyOn(api, 'put').mockImplementation(async (_url, value) => {
    details = value as typeof details
    return { data: { success: true } }
  })
  const user = openInvoice()
  await user.click(
    await screen.findByRole('button', { name: 'Edit receipt information' })
  )
  const dialog = within(screen.getByRole('dialog'))
  const email = dialog.getByRole('textbox', { name: 'Email' })
  await user.clear(email)
  await user.type(email, 'invalid')
  await user.click(dialog.getByRole('button', { name: 'Save' }))
  await waitFor(() => expect(email).toHaveAttribute('aria-invalid', 'true'))
  expect(put).not.toHaveBeenCalled()

  await user.clear(email)
  await user.type(
    dialog.getByRole('textbox', { name: 'Company name' }),
    'Example Company'
  )
  await user.type(
    dialog.getByRole('textbox', { name: 'Tax / VAT ID' }),
    '12345'
  )
  await user.type(
    dialog.getByRole('textbox', { name: 'Street address' }),
    '42 Main Street'
  )
  await user.click(dialog.getByRole('button', { name: 'Save' }))
  expect(await screen.findByText('Example Company')).toBeVisible()
  expect(put).toHaveBeenCalledWith(
    '/api/user/topup/12/invoice',
    expect.objectContaining({
      company: 'Example Company',
      tax_id: '12345',
      address: '42 Main Street',
    })
  )
})

it('keeps the edit dialog open when the server declines the update', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      success: true,
      data: { can_edit: true, invoice_details: initialDetails },
    },
  })
  vi.spyOn(api, 'put').mockResolvedValue({
    data: { success: false, message: 'Invalid receipt information' },
  })
  const user = openInvoice()
  await user.click(
    await screen.findByRole('button', { name: 'Edit receipt information' })
  )
  const dialog = within(screen.getByRole('dialog'))
  const save = dialog.getByRole('button', { name: 'Save' })
  await user.click(save)
  await waitFor(() => expect(save).toBeEnabled())
  expect(dialog.getByRole('textbox', { name: 'Name' })).toHaveValue('Alice')
})

it('downloads the PDF returned by the authenticated receipt endpoint', async () => {
  const pdf = new Blob(['%PDF-1.7'], { type: 'application/pdf' })
  const get = vi
    .spyOn(api, 'get')
    .mockResolvedValueOnce({
      data: { success: true, data: { invoice_no: 'WU-12' } },
    })
    .mockResolvedValueOnce({
      data: pdf,
      headers: {
        'content-type': 'application/pdf',
        'content-disposition': 'attachment; filename="receipt-WU-12.pdf"',
      },
    })
  const createObjectURL = vi.fn(() => 'blob:receipt')
  vi.stubGlobal(
    'URL',
    Object.assign(class extends URL {}, {
      createObjectURL,
      revokeObjectURL: vi.fn(),
    })
  )
  const download = vi
    .spyOn(HTMLAnchorElement.prototype, 'click')
    .mockImplementation(function (this: HTMLAnchorElement) {
      expect(this.download).toBe('receipt-WU-12.pdf')
    })
  const user = openInvoice()
  await user.click(await screen.findByRole('button', { name: 'Download PDF' }))
  await waitFor(() => expect(download).toHaveBeenCalledTimes(1))
  expect(createObjectURL).toHaveBeenCalledWith(pdf)
  expect(get).toHaveBeenLastCalledWith(
    '/api/user/topup/12/invoice',
    expect.objectContaining({
      params: { download: 1 },
      responseType: 'blob',
    })
  )
})

it('links to the official provider invoice without offering receipt editing', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      success: true,
      data: { invoice_url: 'https://pancake.waffo.ai/invoice/12' },
    },
  })
  openInvoice()
  expect(
    await screen.findByRole('link', { name: 'View invoice' })
  ).toHaveAttribute('href', 'https://pancake.waffo.ai/invoice/12')
  expect(screen.queryByRole('button', { name: 'Download PDF' })).toBeNull()
  expect(
    screen.queryByRole('button', { name: 'Edit receipt information' })
  ).toBeNull()
})

it('rejects an invalid order ID without making a receipt request', async () => {
  const get = vi.spyOn(api, 'get')
  openInvoice('1e2')
  expect(await screen.findByText('Unable to load receipt')).toBeVisible()
  expect(get).not.toHaveBeenCalled()
})
