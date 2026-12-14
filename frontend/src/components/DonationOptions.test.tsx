import { describe, expect, it, afterEach } from 'bun:test'
import { render, screen, cleanup } from '@testing-library/react'
import { DonationOptions } from './DonationOptions'

describe('DonationOptions', () => {
  afterEach(() => {
    cleanup()
  })

  it('shows the thatsrekt.eth address and no campaign ask', () => {
    render(<DonationOptions />)
    expect(screen.getByText('thatsrekt.eth')).toBeDefined()
    expect(screen.getByText(/donation address/i)).toBeDefined()
    expect(screen.queryByText(/dao fund/i)).toBeNull()
    expect(screen.queryByText(/donate on the campaign/i)).toBeNull()
  })
})
