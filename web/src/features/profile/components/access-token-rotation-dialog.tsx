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
import { useTranslation } from 'react-i18next'

import { ConfirmDialog } from '@/components/confirm-dialog'

export function AccessTokenRotationDialog(props: {
  target: { name: string; token_hint: string } | null
  onClose: () => void
  onConfirm: () => void
}) {
  const { t } = useTranslation()

  return (
    <ConfirmDialog
      open={props.target !== null}
      onOpenChange={(open) => {
        if (!open) props.onClose()
      }}
      title={t('Rotate access token?')}
      desc={
        <div className='space-y-2'>
          {props.target && (
            <p className='break-all'>
              {props.target.name} · nap_…{props.target.token_hint}
            </p>
          )}
          <p>
            {t(
              'Create a replacement with the same permissions and expiration. Update your applications before revoking the old token.'
            )}
          </p>
        </div>
      }
      confirmText={t('Create replacement')}
      handleConfirm={props.onConfirm}
    />
  )
}
