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
import { act, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { createInstance } from 'i18next'
import { I18nextProvider, initReactI18next } from 'react-i18next'
import { beforeEach, expect, it, vi } from 'vitest'

import { BillingHistoryDialog } from '@/features/wallet/components/dialogs/billing-history-dialog'
import { LanTuPaymentDialog } from '@/features/wallet/components/dialogs/lantu-payment-dialog'
import en from '@/i18n/locales/en.json'
import zh from '@/i18n/locales/zh.json'
import { api } from '@/lib/api'

import { RechargeFormCard } from '../components/recharge-form-card'

const i18n = createInstance()

beforeEach(async () => {
  await i18n.use(initReactI18next).init({
    lng: 'zh',
    fallbackLng: false,
    nsSeparator: false,
    resources: { en, zh },
    interpolation: { escapeValue: false },
  })
})

it('refreshes the wallet after a pending Lantu QR payment succeeds', async () => {
  const get = vi
    .spyOn(api, 'get')
    .mockResolvedValueOnce({
      data: { message: 'success', data: { status: 'pending' } },
    })
    .mockResolvedValueOnce({
      data: { message: 'success', data: { status: 'success' } },
    })
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  const onPaid = vi.fn()
  const onClose = vi.fn()
  const user = userEvent.setup()
  try {
    render(
      <I18nextProvider i18n={i18n}>
        <QueryClientProvider client={client}>
          <LanTuPaymentDialog
            checkout={{
              trade_no: 'test-order',
              pay_link: 'https://checkout.example/qr',
              pay_link_kind: 'qr_image',
              pay_money: '14.60',
            }}
            onClose={onClose}
            onPaid={onPaid}
          />
        </QueryClientProvider>
      </I18nextProvider>
    )
    expect(
      screen.getByRole('img', { name: i18n.t('Scan QR Code') })
    ).toBeVisible()
    expect(screen.getByText(/CNY/)).toBeVisible()
    const refresh = screen.getByRole('button', { name: i18n.t('Refresh') })
    await waitFor(() => expect(refresh).toBeEnabled())
    await user.click(refresh)
    expect(await screen.findByText(i18n.t('Payment completed'))).toBeVisible()
    expect(onPaid).toHaveBeenCalledTimes(1)
    expect(get).toHaveBeenLastCalledWith('/api/user/lantu/status', {
      params: { trade_no: 'test-order' },
    })
    await user.click(screen.getByRole('button', { name: i18n.t('Close') }))
    expect(onClose).toHaveBeenCalledTimes(1)
  } finally {
    client.clear()
    get.mockRestore()
  }
})

it('translates billing history statuses and updates them when the language changes', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      success: true,
      data: {
        total: 3,
        items: ['success', 'pending', 'expired'].map((status, id) => ({
          id: id + 1,
          status,
          amount: 10,
          money: 10,
          trade_no: `order-${id}`,
          payment_method: 'stripe',
          create_time: 1,
        })),
      },
    },
  })
  const root = createRootRoute({
    component: () => <BillingHistoryDialog open onOpenChange={vi.fn()} />,
  })
  const invoice = createRoute({
    getParentRoute: () => root,
    path: '/invoice/$invoiceId',
  })
  const router = createRouter({
    routeTree: root.addChildren([invoice]),
    history: createMemoryHistory({ initialEntries: ['/'] }),
  })
  render(
    <I18nextProvider i18n={i18n}>
      <RouterProvider router={router} />
    </I18nextProvider>
  )
  await screen.findByText('order-0')
  for (const label of ['成功', '待确认', '已过期']) {
    expect(screen.getByText(label)).toBeVisible()
  }
  expect(screen.getAllByRole('link')).toHaveLength(1)
  expect(screen.getByRole('link', { name: '查看收据' })).toHaveAttribute(
    'href',
    '/invoice/1'
  )
  await act(() => i18n.changeLanguage('en'))
  for (const label of ['Success', 'Pending', 'Expired']) {
    expect(screen.getByText(label)).toBeVisible()
  }
})

it.each([
  { priceRatio: 7.3, paid: '584', saved: '146', full: '146' },
  { priceRatio: 0.000123, paid: '0.0098', saved: '0.0025', full: '0.0025' },
])(
  'translates recharge presets and minimum amount without changing precision at price ratio $priceRatio',
  async ({ priceRatio, paid, saved, full }) => {
    render(
      <I18nextProvider i18n={i18n}>
        <RechargeFormCard
          topupInfo={{
            enable_online_topup: true,
            enable_stripe_topup: false,
            pay_methods: [],
            min_topup: 1,
            stripe_min_topup: 1,
            amount_options: [100, 20],
            discount: {},
          }}
          presetAmounts={[{ value: 100, discount: 0.8 }, { value: 20 }]}
          selectedPreset={null}
          topupAmount={1}
          paymentAmount={priceRatio}
          priceRatio={priceRatio}
          calculating={false}
          paymentLoading={null}
          redemptionCode=''
          redeeming={false}
          onSelectPreset={vi.fn()}
          onTopupAmountChange={vi.fn()}
          onPaymentMethodSelect={vi.fn()}
          onRedemptionCodeChange={vi.fn()}
          onRedeem={vi.fn()}
        />
      </I18nextProvider>
    )
    expect(screen.getByRole('button', { name: /^100 / })).toHaveTextContent(
      `优惠 20%支付 ${paid} • 节省 ${saved}`
    )
    expect(screen.getByRole('button', { name: /^20 / })).toHaveTextContent(
      `支付 ${full}`
    )
    expect(screen.getByPlaceholderText('最低 1')).toBeVisible()
    await act(() => i18n.changeLanguage('en'))
    expect(screen.getByRole('button', { name: /^100 / })).toHaveTextContent(
      `20% OFFPay ${paid} • Save ${saved}`
    )
    expect(screen.getByRole('button', { name: /^20 / })).toHaveTextContent(
      `Pay ${full}`
    )
    expect(screen.getByPlaceholderText('Minimum 1')).toBeVisible()
  }
)
