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
import { useState } from 'react'
import i18next from 'i18next'

import { useIsMobile } from '@/hooks/use-mobile'
import { handleServerError } from '@/lib/handle-server-error'

import { isApiSuccess, requestLanTuPayment } from '../api'
import type { LanTuCheckout } from '../types'

export function useLanTuPayment() {
  const mobile = useIsMobile()
  const [checkout, setCheckout] = useState<LanTuCheckout | null>(null)
  const [processing, setProcessing] = useState(false)

  async function start(amount: number) {
    setProcessing(true)
    try {
      const response = await requestLanTuPayment(
        amount,
        mobile ? 'h5' : 'native'
      )
      if (!isApiSuccess(response) || !response.data) {
        handleServerError(response, i18next.t('Payment request failed'))
        return false
      }
      const payment = response.data
      const link = new URL(payment.pay_link)
      const isHTTPS =
        link.protocol === 'https:' && !link.username && !link.password
      if (payment.pay_link_kind === 'url' && isHTTPS) {
        window.location.assign(link.href)
      } else if (
        (payment.pay_link_kind === 'qr_image' && isHTTPS) ||
        (payment.pay_link_kind === 'qr_text' &&
          (isHTTPS || link.protocol === 'weixin:'))
      ) {
        setCheckout(payment)
      } else {
        handleServerError(undefined, i18next.t('Invalid payment redirect URL'))
        return false
      }
      return true
    } catch (error) {
      handleServerError(error, i18next.t('Payment request failed'))
      return false
    } finally {
      setProcessing(false)
    }
  }

  return { checkout, processing, start, close: () => setCheckout(null) }
}

