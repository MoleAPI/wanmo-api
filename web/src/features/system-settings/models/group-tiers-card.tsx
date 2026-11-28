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
import { useId, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { z } from 'zod'

import { JsonCodeEditor } from '@/components/json-code-editor'
import { Button } from '@/components/ui/button'
import { getServerErrorMessage } from '@/lib/server-error-message'

import { SettingsCard } from '../components/settings-card'
import { useUpdateOption } from '../hooks/use-update-option'
import { formatJsonForTextarea } from './utils'

export const GROUP_TIERS_OPTION = 'group_tier_setting.tiers'

const tierRegistry = z.record(
  z.string().trim().min(1),
  z.looseObject({
    tier: z.enum(['default', 'discount', 'relay', 'temp', 'free', 'custom']),
    display_order: z.int().optional(),
    public: z.boolean().optional(),
    ims_managed: z.boolean().optional(),
    description: z.string().optional(),
    allow_default_ratio_override: z.boolean().optional(),
  })
)

export function GroupTiersCard(props: { value: string }) {
  const { t } = useTranslation()
  const errorId = useId()
  const option = useUpdateOption()
  const [draft, setDraft] = useState<string | null>(null)
  const [saved, setSaved] = useState<{
    baseline: string
    value: string
  } | null>(null)
  const [validationError, setValidationError] = useState('')
  const baseline = formatJsonForTextarea(props.value) || '{}'
  const value = draft ?? (saved?.baseline === baseline ? saved.value : baseline)
  const error =
    validationError ||
    (option.isError ? getServerErrorMessage(option.error) : '')

  const save = async () => {
    if (draft === null || option.isPending) return
    let parsed: unknown
    try {
      parsed = JSON.parse(draft)
    } catch {
      setValidationError(t('Invalid JSON'))
      return
    }
    const result = tierRegistry.safeParse(parsed)
    if (!result.success) {
      const path = result.error.issues[0]?.path.join('.') || GROUP_TIERS_OPTION
      setValidationError(t('Invalid group tier registry at {{path}}', { path }))
      return
    }
    try {
      await option.mutateAsync({
        key: GROUP_TIERS_OPTION,
        value: JSON.stringify(parsed),
      })
      setSaved({ baseline, value: formatJsonForTextarea(draft) })
      setDraft(null)
    } catch {
      // Keep the draft when the server rejects the registry.
    }
  }

  return (
    <SettingsCard
      title={t('Group Tiers')}
      description={t(
        'Map group names to tiers. The Public flag shows the tier in the catalog. IMS managed lets IMS target the group.'
      )}
    >
      <div className='space-y-3'>
        <p className='text-muted-foreground text-sm'>
          {t('Supported tiers: {{tiers}}', {
            tiers: 'default, discount, relay, temp, free, custom',
          })}
        </p>
        <p className='text-muted-foreground text-sm'>
          {t('Example')}{' '}
          <code className='break-all'>
            {
              '{"default":{"tier":"default","display_order":0,"public":true,"ims_managed":false,"description":""}}'
            }
          </code>
        </p>
        <JsonCodeEditor
          value={value}
          onChange={(next) => {
            setDraft(next)
            setValidationError('')
            if (option.isError) option.reset()
          }}
          ariaLabel={t('Group Tiers')}
          aria-invalid={Boolean(error) || undefined}
          aria-describedby={error ? errorId : undefined}
          disabled={option.isPending}
        />
        {error && (
          <p id={errorId} role='alert' className='text-destructive text-sm'>
            {error}
          </p>
        )}
        <Button
          type='button'
          disabled={draft === null || option.isPending}
          onClick={() => void save()}
        >
          {option.isPending ? t('Saving...') : t('Save')}
        </Button>
      </div>
    </SettingsCard>
  )
}
