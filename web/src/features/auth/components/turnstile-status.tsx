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
import { ShieldAlert, ShieldCheck } from 'lucide-react'
import { useTranslation } from 'react-i18next'

export function TurnstileStatus(props: { verified: boolean }) {
  const { t } = useTranslation()
  const Icon = props.verified ? ShieldCheck : ShieldAlert

  return (
    <p
      role='status'
      className='text-muted-foreground mt-2 flex items-center gap-1.5 text-xs'
    >
      <Icon className='size-3.5' aria-hidden='true' />
      {props.verified
        ? t('Security check completed')
        : t('Security check required')}
    </p>
  )
}
