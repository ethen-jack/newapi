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
import { useState } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import {
  SideDrawerSection,
  SideDrawerSectionHeader,
} from '@/components/drawer-layout'
import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import { Button } from '@/components/ui/button'
import {
  Combobox,
  ComboboxContent,
  ComboboxInput,
  ComboboxItem,
  ComboboxList,
  ComboboxEmpty,
  useComboboxAnchor,
} from '@/components/ui/combobox'
import {
  getChannelUserRateLimits,
  saveChannelUserRateLimits,
} from '@/features/channels/api'
import { NumericSpinnerInput } from '@/features/channels/components/numeric-spinner-input'
import type { ChannelUserRateLimits } from '@/features/channels/types'
import { searchUsers } from '@/features/users/api'
import type { User } from '@/features/users/types'
import { useDebounce } from '@/hooks/use-debounce'
import { requireServerSuccess } from '@/lib/server-error-message'

type Props = { channelId: number | null; writable: boolean }

export function ChannelUserRpmSection(props: Props) {
  const { t } = useTranslation()
  return (
    <SideDrawerSection>
      <SideDrawerSectionHeader title={t('Per-user channel RPM')} />
      {props.channelId == null ? (
        <p>{t('Save the channel before configuring RPM limits.')}</p>
      ) : (
        <ChannelRpmEditor
          key={props.channelId}
          id={props.channelId}
          writable={props.writable}
        />
      )}
    </SideDrawerSection>
  )
}

function ChannelRpmEditor(props: { id: number; writable: boolean }) {
  const { t } = useTranslation()
  const client = useQueryClient()
  const key = ['channels', props.id, 'user-rate-limits']
  const query = useQuery({
    queryKey: key,
    queryFn: () => getChannelUserRateLimits(props.id),
  })
  const [draft, setDraft] = useState<ChannelUserRateLimits | null>(null)
  const limits = draft ?? query.data
  const [search, setSearch] = useState('')
  const term = useDebounce(search.trim(), 250)
  const users = useQuery({
    queryKey: ['users', 'rpm-search', term],
    enabled: props.writable && !!term,
    queryFn: async () =>
      requireServerSuccess(await searchUsers({ keyword: term })).data?.items ??
      [],
  })
  const anchor = useComboboxAnchor()
  const save = useMutation({
    mutationFn: (data: ChannelUserRateLimits) =>
      saveChannelUserRateLimits(props.id, {
        default_rpm: data.default_rpm || null,
        users: data.users.map(({ user_id, rpm }) => ({ user_id, rpm })),
      }),
    onSuccess: async (_, data) => {
      client.setQueryData(key, data)
      setDraft(null)
      toast.success(t('Saved successfully'))
      await client.invalidateQueries({ queryKey: key })
    },
  })
  if (!limits) {
    return query.isError ? (
      <ErrorState onRetry={() => void query.refetch()} />
    ) : (
      <LoadingState inline message={t('Loading...')} />
    )
  }
  const disabled = !props.writable || save.isPending
  const options =
    term && term === search.trim()
      ? (users.data?.filter(
          (u) =>
            !u.DeletedAt && !limits.users.some((row) => row.user_id === u.id)
        ) ?? [])
      : []
  return (
    <div className='space-y-3'>
      <p>
        {t(
          'User overrides take priority. Set RPM to 0 for unlimited requests.'
        )}
      </p>
      <NumericSpinnerInput
        label={t('Default user RPM')}
        value={limits.default_rpm}
        min={0}
        max={1000000}
        disabled={disabled}
        onChange={(rpm) => setDraft({ ...limits, default_rpm: rpm || null })}
      />
      {limits.users.map((row) => (
        <div
          role='group'
          aria-label={row.username}
          className='flex flex-wrap items-center gap-2'
          key={row.user_id}
        >
          <span>{row.username}</span>
          {row.deleted && <span>{t('Deleted')}</span>}
          <NumericSpinnerInput
            label='RPM'
            value={row.rpm}
            min={0}
            max={1000000}
            disabled={disabled}
            onChange={(rpm) =>
              setDraft({
                ...limits,
                users: limits.users.map((user) =>
                  user.user_id === row.user_id ? { ...row, rpm } : user
                ),
              })
            }
          />
          <Button
            type='button'
            variant='ghost'
            disabled={disabled}
            onClick={() =>
              setDraft({
                ...limits,
                users: limits.users.filter(
                  (user) => user.user_id !== row.user_id
                ),
              })
            }
          >
            {t('Remove')}
          </Button>
        </div>
      ))}
      {props.writable && (
        <Combobox<User>
          items={options}
          filter={null}
          inputValue={search}
          value={null}
          disabled={disabled}
          itemToStringLabel={(user) => user.username}
          onInputValueChange={(value, details) => {
            if (details.reason === 'input-change') setSearch(value)
          }}
          onValueChange={(user) => {
            if (!user) return
            setDraft({
              ...limits,
              users: [
                ...limits.users,
                {
                  user_id: user.id,
                  username: user.username,
                  deleted: false,
                  rpm: limits.default_rpm ?? 0,
                },
              ],
            })
            setSearch('')
          }}
        >
          <div ref={anchor}>
            <ComboboxInput
              aria-label={t('Add user')}
              placeholder={t('Add user')}
            />
          </div>
          <ComboboxContent anchor={anchor}>
            <ComboboxEmpty>
              {users.isFetching ? t('Loading...') : t('No results found')}
            </ComboboxEmpty>
            <ComboboxList>
              {(user: User) => (
                <ComboboxItem key={user.id} value={user}>
                  {user.username} (#{user.id})
                </ComboboxItem>
              )}
            </ComboboxList>
          </ComboboxContent>
        </Combobox>
      )}
      <p className='text-muted-foreground text-sm'>
        {t(
          'Requests over the limit return 429 without switching channels. Configure each channel that serves the same model in a group. Without Redis, each node counts separately.'
        )}
      </p>
      {props.writable && (
        <Button
          type='button'
          disabled={!draft || disabled}
          onClick={() => save.mutate(limits)}
        >
          {t('Save RPM limits')}
        </Button>
      )}
    </div>
  )
}
