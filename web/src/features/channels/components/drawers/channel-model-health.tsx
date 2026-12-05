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
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'

import { ConfirmDialog } from '@/components/confirm-dialog'
import { EmptyState } from '@/components/empty-state'
import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import { StatusBadge } from '@/components/status-badge'
import { Button } from '@/components/ui/button'
import { toIntlLocale } from '@/i18n/languages'
import { formatNumber } from '@/lib/format'
import { getServerErrorMessage } from '@/lib/server-error-message'

import { getChannelModelHealth, updateChannelModelHealth } from '../../api'
import { channelsQueryKeys } from '../../lib/channel-actions'
import type { ModelHealthAction } from '../../lib/model-health'

export function ChannelModelHealthPanel(props: {
  channelId: number
  canOperate: boolean
}) {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const client = useQueryClient()
  const queryKey = [
    ...channelsQueryKeys.detail(props.channelId),
    'model-health',
  ]
  const [pending, setPending] = useState<{
    model: string
    action: ModelHealthAction
  } | null>(null)
  const [now, setNow] = useState(() => Date.now())
  const health = useQuery({
    queryKey,
    queryFn: ({ signal }) => getChannelModelHealth(props.channelId, signal),
    meta: { errorToast: false },
    refetchInterval: 30_000,
  })
  const hasCountdown = health.data?.models.some(
    (model) =>
      !model.manual_disabled &&
      model.auto_paused &&
      model.probe_mode === 'auto' &&
      model.next_probe_at
  )
  useEffect(() => {
    if (!hasCountdown) return
    const tick = () => setNow(Date.now())
    tick()
    const timer = window.setInterval(tick, 1_000)
    return () => window.clearInterval(timer)
  }, [hasCountdown])

  const update = useMutation({
    mutationFn: ({ model, action }: NonNullable<typeof pending>) =>
      updateChannelModelHealth(props.channelId, model, action),
    retry: false,
    onSuccess: async () => {
      await Promise.all([
        client.invalidateQueries({ queryKey }),
        client.invalidateQueries({ queryKey: channelsQueryKeys.lists() }),
      ])
      setPending(null)
    },
  })
  const actionLabels = {
    retest: t('Retest'),
    manual_disable: t('Manually disable'),
    manual_enable: t('Manually enable'),
    clear_auto: t('Clear automatic state'),
  }
  const actionDetails = (model: string) => ({
    retest: t(
      'Send a test request for {{model}}. This may incur upstream charges.',
      { model }
    ),
    manual_disable: t(
      'Stop routing requests to {{model}} until it is manually enabled.',
      { model }
    ),
    manual_enable: t(
      'Allow requests to {{model}} and clear its automatic state.',
      { model }
    ),
    clear_auto: t(
      'Reset the circuit breaker for {{model}}. Any manual disable remains active.',
      { model }
    ),
  })

  if (health.isPending) return <LoadingState />
  if (!health.data) {
    return (
      <ErrorState
        description={getServerErrorMessage(health.error)}
        onRetry={() => void health.refetch()}
      />
    )
  }
  if (!health.data.models.length) {
    return <EmptyState title={t('No models configured')} />
  }
  return (
    <>
      <ul className='space-y-2'>
        {health.data.models.map((model) => {
          let label = t('Available')
          let variant: 'success' | 'danger' | 'warning' | 'neutral' = 'success'
          if (model.manual_disabled) {
            label = t('Manually disabled')
            variant = 'neutral'
          } else if (model.auto_paused) {
            label =
              model.probe_mode === 'auto'
                ? t('Circuit open')
                : t('Manual retest required')
            variant = 'danger'
          } else if (model.status === 'recovering') {
            label = t('Recovery trial')
            variant = 'warning'
          }
          const nextProbe =
            !model.manual_disabled &&
            model.auto_paused &&
            model.probe_mode === 'auto' &&
            model.next_probe_at
          const seconds = nextProbe
            ? Math.max(0, Math.ceil((nextProbe * 1000 - now) / 1000))
            : 0
          const failure = model.last_failure
          const detail = [
            model.manual_reason || model.pause_reason,
            failure?.status_code && `HTTP ${failure.status_code}`,
            failure?.error_type,
            failure?.error_code,
          ]
            .filter(Boolean)
            .join(' · ')

          return (
            <li key={model.model} className='space-y-2 rounded-md border p-3'>
              <div className='flex flex-wrap items-center gap-2'>
                <span className='font-medium break-all'>{model.model}</span>
                <StatusBadge
                  label={label}
                  variant={variant}
                  type='badge'
                  size='sm'
                  copyable={false}
                />
              </div>
              <div className='text-muted-foreground flex flex-wrap gap-x-3 gap-y-1 text-xs'>
                {health.data?.history_available && (
                  <span>
                    {t('Failures today: {{total}}', {
                      total: formatNumber(model.today.failures, locale),
                    })}
                  </span>
                )}
                <span>
                  {t('Breaker strikes: {{total}}', {
                    total: formatNumber(model.strikes, locale),
                  })}
                </span>
                {Boolean(nextProbe) && (
                  <span>
                    {seconds > 0
                      ? t('Next probe in {{seconds}} s', {
                          seconds: formatNumber(seconds, locale),
                        })
                      : t('Probe due')}
                  </span>
                )}
              </div>
              {detail && (
                <p className='text-muted-foreground text-xs break-all'>
                  {detail}
                </p>
              )}
              {props.canOperate && (
                <div className='flex flex-wrap gap-2'>
                  {(
                    [
                      'retest',
                      model.manual_disabled
                        ? 'manual_enable'
                        : 'manual_disable',
                      'clear_auto',
                    ] as const
                  ).map((action) => (
                    <Button
                      key={action}
                      type='button'
                      variant='outline'
                      size='sm'
                      disabled={
                        update.isPending ||
                        (action === 'clear_auto' &&
                          !model.auto_paused &&
                          model.strikes === 0 &&
                          model.status !== 'recovering')
                      }
                      onClick={() => setPending({ model: model.model, action })}
                    >
                      {actionLabels[action]}
                    </Button>
                  ))}
                </div>
              )}
            </li>
          )
        })}
      </ul>
      <ConfirmDialog
        open={pending !== null}
        onOpenChange={(open) => {
          if (!open && !update.isPending) setPending(null)
        }}
        title={pending && actionLabels[pending.action]}
        desc={pending ? actionDetails(pending.model)[pending.action] : ''}
        confirmText={pending && actionLabels[pending.action]}
        destructive={pending?.action === 'manual_disable'}
        isLoading={update.isPending}
        disabled={!props.canOperate}
        handleConfirm={() => {
          if (pending && props.canOperate && !update.isPending) {
            update.mutate(pending)
          }
        }}
      />
    </>
  )
}
