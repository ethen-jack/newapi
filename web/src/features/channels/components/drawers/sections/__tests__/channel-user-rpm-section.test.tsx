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
  cleanup,
  render,
  screen,
  within,
  waitFor,
} from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it, vi } from 'vitest'

import { api } from '@/lib/api'

import { ChannelUserRpmSection } from '../channel-user-rpm-section'

function show(channelId: number | null, writable = true) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  render(
    <QueryClientProvider client={client}>
      <ChannelUserRpmSection channelId={channelId} writable={writable} />
    </QueryClientProvider>
  )
}
afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
})

it('prompts to save a new channel before loading limits', () => {
  const get = vi.spyOn(api, 'get')
  show(null)
  expect(
    screen.getByText('Save the channel before configuring RPM limits.')
  ).toBeVisible()
  expect(get).not.toHaveBeenCalled()
})

it('saves a cleared default as null and keeps a deleted user exemption across a failed save', async () => {
  const user = userEvent.setup()
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      success: true,
      data: {
        default_rpm: 1,
        users: [{ user_id: 7, username: 'former', rpm: 0, deleted: true }],
      },
    },
  })
  const put = vi
    .spyOn(api, 'put')
    .mockRejectedValueOnce(new Error('offline'))
    .mockResolvedValueOnce({ data: { success: true } })
  show(12)
  expect(
    within(await screen.findByRole('group', { name: 'former' })).getByText(
      'Deleted'
    )
  ).toBeVisible()
  await user.click(screen.getAllByRole('button', { name: 'Decrement' })[0])
  const save = screen.getByRole('button', { name: 'Save RPM limits' })
  await user.click(save)
  await waitFor(() => expect(save).toBeEnabled())
  await user.click(save)
  expect(put).toHaveBeenCalledTimes(2)
  expect(put).toHaveBeenLastCalledWith('/api/channel/12/user_rate_limits', {
    default_rpm: null,
    users: [{ user_id: 7, rpm: 0 }],
  })
})

it('adds a searched user and removes the override before saving', async () => {
  const user = userEvent.setup()
  vi.spyOn(api, 'get').mockImplementation(async (url) => ({
    data: {
      success: true,
      data: url.startsWith('/api/user/search')
        ? { items: [{ id: 4, username: 'alice' }] }
        : { default_rpm: 12, users: [] },
    },
  }))
  const put = vi
    .spyOn(api, 'put')
    .mockResolvedValue({ data: { success: true } })
  show(9)
  await user.type(await screen.findByRole('combobox'), 'alice')
  await user.click(await screen.findByRole('option', { name: /alice/ }))
  const row = screen.getByRole('group', { name: 'alice' })
  expect(within(row).getByRole('button', { name: '12' })).toBeVisible()
  await user.click(within(row).getByRole('button', { name: 'Remove' }))
  await user.click(screen.getByRole('button', { name: 'Save RPM limits' }))
  expect(put).toHaveBeenCalledWith('/api/channel/9/user_rate_limits', {
    default_rpm: 12,
    users: [],
  })
})
