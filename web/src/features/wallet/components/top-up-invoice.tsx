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
import { zodResolver } from '@hookform/resolvers/zod'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { useState } from 'react'
import { useForm } from 'react-hook-form'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { Dialog } from '@/components/dialog'
import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import { StatusBadge } from '@/components/status-badge'
import { Button, buttonVariants } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { handleServerError } from '@/lib/handle-server-error'
import {
  getServerErrorMessage,
  translateServerText,
} from '@/lib/server-error-message'

import {
  downloadTopUpInvoice,
  getTopUpInvoice,
  updateTopUpInvoice,
} from '../api'
import {
  getProviderInvoiceUrl,
  getTopUpInvoiceDetailsSchema,
  parseInvoiceId,
} from '../lib/invoice'
import type { TopUpInvoiceDetails } from '../types'

export function TopUpInvoicePage(props: { invoiceId: string }) {
  const { t } = useTranslation()
  const queryClient = useQueryClient()
  const [editing, setEditing] = useState(false)
  const invoiceId = parseInvoiceId(props.invoiceId) ?? 0
  const queryKey = ['top-up-invoice', invoiceId]
  const query = useQuery({
    queryKey,
    enabled: invoiceId > 0,
    queryFn: () => getTopUpInvoice(invoiceId),
    retry: false,
    meta: { errorToast: false },
  })
  const form = useForm<TopUpInvoiceDetails>({
    resolver: zodResolver(getTopUpInvoiceDetailsSchema(t)),
  })
  const reportError = (error: unknown, fallback: string) =>
    handleServerError(error, fallback, {
      title: translateServerText(t, getServerErrorMessage(error, fallback)),
    })
  const updateMutation = useMutation({
    mutationFn: (details: TopUpInvoiceDetails) =>
      updateTopUpInvoice(invoiceId, details),
    onSuccess: async () => {
      await queryClient.invalidateQueries({ queryKey })
      setEditing(false)
      toast.success(t('Receipt information updated'))
    },
    onError: (error) =>
      reportError(error, t('Unable to save receipt information')),
  })
  const downloadMutation = useMutation({
    mutationFn: (invoiceNo: string) =>
      downloadTopUpInvoice(invoiceId, invoiceNo),
    onError: (error) => reportError(error, t('Unable to download receipt')),
  })
  const invoice = query.data
  const providerUrl =
    invoice?.invoice_url && getProviderInvoiceUrl(invoice.invoice_url)
  const fields = [
    ['name', t('Name')],
    ['email', t('Email')],
    ['company', t('Company name')],
    ['tax_id', t('Tax / VAT ID')],
    ['address', t('Street address')],
    ['city', t('City')],
    ['state', t('State / Province')],
    ['postal_code', t('Postal code')],
    ['country', t('Country / Region')],
  ] as const

  if (invoiceId && query.isPending) {
    return (
      <LoadingState
        className='min-h-screen'
        message={t('Loading receipt...')}
      />
    )
  }

  return (
    <main className='mx-auto my-6 max-w-3xl space-y-6 rounded-xl border p-4 sm:p-8'>
      <div className='flex flex-wrap gap-2'>
        <Link
          to='/wallet'
          search={{ show_history: true }}
          className={buttonVariants({ variant: 'outline' })}
        >
          {t('Back')}
        </Link>
        {providerUrl && (
          <a
            href={providerUrl}
            target='_blank'
            rel='noopener noreferrer'
            className={buttonVariants()}
          >
            {t('View invoice')}
          </a>
        )}
        {invoice && !invoice.invoice_url && (
          <>
            {invoice.can_edit && (
              <Button
                variant='outline'
                onClick={() => {
                  form.reset(invoice.invoice_details)
                  setEditing(true)
                }}
              >
                {t('Edit receipt information')}
              </Button>
            )}
            <Button
              onClick={() => downloadMutation.mutate(invoice.invoice_no)}
              disabled={downloadMutation.isPending}
              aria-busy={downloadMutation.isPending}
            >
              {t('Download PDF')}
            </Button>
          </>
        )}
      </div>

      {!invoice || (invoice.invoice_url && !providerUrl) ? (
        <ErrorState
          title={t('Unable to load receipt')}
          description={
            query.error
              ? translateServerText(t, getServerErrorMessage(query.error, ''))
              : undefined
          }
          onRetry={invoiceId ? () => void query.refetch() : undefined}
        />
      ) : (
        <>
          <header className='flex flex-wrap items-center justify-between gap-3 border-b pb-4'>
            <div className='min-w-0'>
              <p className='text-muted-foreground text-sm wrap-anywhere'>
                {invoice.system_name}
              </p>
              <h1 className='text-2xl font-semibold'>
                {providerUrl ? t('Invoice') : t('Top-up receipt')}
              </h1>
            </div>
            <StatusBadge label={t('Paid')} variant='success' copyable={false} />
          </header>
          <dl className='grid gap-4 sm:grid-cols-2'>
            {[
              [t('Receipt No.'), providerUrl ? '' : invoice.invoice_no],
              [t('Order No.'), invoice.trade_no],
              [t('Gateway Order No.'), invoice.gateway_trade_no],
              [t('Issued At'), invoice.issued_at],
              [t('Completed At'), invoice.completed_at],
              [t('Provider'), invoice.payment_provider],
              [t('Payment Method'), invoice.payment_method],
              [t('Top-up Amount'), invoice.top_up_amount],
              [t('Credited Quota'), invoice.credited_quota],
              [t('Paid Amount'), invoice.paid_amount],
              [t('Customer'), invoice.customer_name],
              [t('Email'), invoice.customer_email],
              [t('Company name'), invoice.customer_company],
              [t('Tax / VAT ID'), invoice.customer_tax_id],
              [t('Billing address'), invoice.customer_address],
            ]
              .filter(([, value]) => Boolean(value))
              .map(([label, value]) => (
                <div key={label} className='min-w-0'>
                  <dt className='text-muted-foreground text-xs'>{label}</dt>
                  <dd className='text-sm wrap-anywhere'>{value}</dd>
                </div>
              ))}
          </dl>
        </>
      )}

      <Dialog
        open={editing}
        onOpenChange={(open) => !updateMutation.isPending && setEditing(open)}
        title={t('Edit receipt information')}
        footer={
          <>
            <Button
              variant='outline'
              onClick={() => setEditing(false)}
              disabled={updateMutation.isPending}
            >
              {t('Cancel')}
            </Button>
            <Button
              type='submit'
              form='invoice-details-form'
              disabled={updateMutation.isPending}
              aria-busy={updateMutation.isPending}
            >
              {t('Save')}
            </Button>
          </>
        }
      >
        <form
          id='invoice-details-form'
          className='grid gap-4 sm:grid-cols-2'
          noValidate
          onSubmit={form.handleSubmit((details) =>
            updateMutation.mutate(details)
          )}
        >
          {fields.map(([name, label]) => {
            const error = form.formState.errors[name]
            const errorId = `invoice-${name}-error`
            return (
              <label key={name} className='grid gap-1.5'>
                <span className='text-sm font-medium'>{label}</span>
                <Input
                  type={name === 'email' ? 'email' : 'text'}
                  disabled={updateMutation.isPending}
                  aria-invalid={Boolean(error)}
                  aria-describedby={error ? errorId : undefined}
                  {...form.register(name)}
                />
                {error && (
                  <span id={errorId} className='text-destructive text-xs'>
                    {error.message}
                  </span>
                )}
              </label>
            )
          })}
        </form>
      </Dialog>
    </main>
  )
}
