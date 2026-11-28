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
import { cleanup, render, screen } from '@testing-library/react'
import { afterEach, expect, test } from 'vitest'

import { channelSchema } from '../../types'
import { ChannelHealthBadges } from '../channel-health-badges'

afterEach(cleanup)

test('marks IMS channels and counts only configured paused models once', () => {
  const channel = channelSchema.parse({
    id: 1,
    name: 'IMS channel',
    type: 1,
    key: '',
    status: 1,
    created_time: 0,
    test_time: 0,
    response_time: 0,
    balance_updated_time: 0,
    tag: 'ims-managed-1',
    models: 'a,a,b',
    other_info:
      '{"channel_probe":{"models":{"a":{"auto_paused":true},"b":{"manual_disabled":true},"gone":{"auto_paused":true}}}}',
  })
  render(<ChannelHealthBadges channel={channel} />)
  expect(screen.getByText('IMS managed')).toBeVisible()
  expect(screen.getByText('Models paused: 1')).toBeVisible()
})
