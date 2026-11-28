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
import { useQuery } from '@tanstack/react-query'
import { QRCodeSVG } from 'qrcode.react'
import { useEffect } from 'react'
import { useTranslation } from 'react-i18next'

import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'

import {
  getLanTuOrderStatus,
  isApiSuccess,
} from '../../api'
import { formatCurrency } from '../../lib/format'
import type { LanTuCheckout } from '../../types'

export function LanTuPaymentDialog(props: {
  checkout: LanTuCheckout | null
  onClose: () => void
  onPaid: () => void
}) {
  const { t } = useTranslation()
  const { checkout, onClose, onPaid } = props
  const tradeNo = checkout?.trade_no
  const query = useQuery({
    queryKey: ['wallet', 'lantu', tradeNo],
    enabled: Boolean(tradeNo),
    refetchInterval: (query) =>
      !query.state.data || query.state.data === 'pending' ? 5000 : false,
    meta: { errorToast: false },
    queryFn: async () => {
      if (!tradeNo) throw new Error(t('Order not found'))
      const response = await getLanTuOrderStatus(tradeNo)
      if (isApiSuccess(response)) return response.data?.status ?? 'pending'
      throw new Error(t('Unable to check payment status'))
    },
  })

  const paid = query.data === 'success'
  const failed = Boolean(query.data && query.data !== 'pending' && !paid)
  let description = t('Scan QR Code')
  if (paid) description = t('Payment completed')
  if (failed) description = t('Payment was not completed')
  useEffect(() => {
    if (paid) onPaid()
  }, [paid, onPaid])

  return (
    <Dialog
      open={Boolean(checkout)}
      onOpenChange={(open) => {
        if (!open) onClose()
      }}
    >
      <DialogContent className='sm:max-w-sm'>
        <DialogHeader>
          <DialogTitle>{t('Lantu (WeChat Pay)')}</DialogTitle>
          <DialogDescription>{description}</DialogDescription>
        </DialogHeader>
        {checkout && !paid && !failed && (
          <div className='mx-auto space-y-4 text-center'>
            {checkout.pay_link_kind === 'qr_image' ? (
              <img
                src={checkout.pay_link}
                alt={t('Scan QR Code')}
                className='size-48'
                referrerPolicy='no-referrer'
              />
            ) : (
              <QRCodeSVG
                value={checkout.pay_link}
                size={192}
                title={t('Scan QR Code')}
              />
            )}
            <p>{formatCurrency(checkout.pay_money)} CNY</p>
            {query.isError && (
              <p role='status'>{t('Unable to check payment status')}</p>
            )}
          </div>
        )}
        <DialogFooter>
          {!paid && !failed && (
            <Button
              type='button'
              variant='outline'
              onClick={() => void query.refetch()}
              disabled={query.isFetching}
            >
              {t('Refresh')}
            </Button>
          )}
          <Button type='button' onClick={onClose}>
            {t('Close')}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
