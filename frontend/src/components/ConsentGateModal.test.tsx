import { render, screen, fireEvent, waitFor } from '@solidjs/testing-library'
import { describe, expect, it, vi, beforeEach } from 'vitest'
import { ConsentGateModal } from './ConsentGateModal'
import * as AuthContextModule from '../context/AuthContext'

describe('ConsentGateModal', () => {
  const mockAcceptConsent = vi.fn()
  const mockLogout = vi.fn()

  beforeEach(() => {
    vi.restoreAllMocks()
    vi.spyOn(AuthContextModule, 'useAuth').mockReturnValue({
      user: () => ({
        id: 'u-1',
        email: 'trader@example.com',
        username: 'trader1',
        name: 'Trader One',
        role: 'user',
        requiresConsent: true,
      }),
      isLoading: () => false,
      isAuthenticated: () => true,
      login: vi.fn(),
      register: vi.fn(),
      acceptConsent: mockAcceptConsent,
      logout: mockLogout,
      refetchUser: vi.fn(),
      updateProfile: vi.fn(),
      updatePassword: vi.fn(),
    })
  })

  it('requires checking the consent box before submitting and allows expanding full terms', async () => {
    mockAcceptConsent.mockResolvedValueOnce(undefined)
    render(() => <ConsentGateModal />)

    expect(screen.getByRole('dialog', { name: /terms & risk disclosure/i })).toBeInTheDocument()
    expect(screen.queryByText(/Waiver of Exchange Investor Grievance Recourse/i)).not.toBeInTheDocument()

    // Submit without checking
    fireEvent.click(screen.getByRole('button', { name: /accept & continue/i }))
    expect(mockAcceptConsent).not.toHaveBeenCalled()
    expect(await screen.findByRole('alert')).toHaveTextContent(/accept the Terms of Service/i)

    // Expand full T&C
    fireEvent.click(screen.getByRole('button', { name: /read full terms/i }))
    expect(screen.getByText(/Waiver of Exchange Investor Grievance Recourse/i)).toBeInTheDocument()

    // Check and submit
    fireEvent.click(screen.getByRole('checkbox'))
    fireEvent.click(screen.getByRole('button', { name: /accept & continue/i }))

    await waitFor(() => {
      expect(mockAcceptConsent).toHaveBeenCalledWith({
        acceptedTerms: true,
        consentVersion: '2026-12-22.v1',
      })
    })
  })

  it('allows signing out from the consent gate', () => {
    mockLogout.mockResolvedValueOnce(undefined)
    render(() => <ConsentGateModal />)

    fireEvent.click(screen.getByRole('button', { name: /sign out/i }))
    expect(mockLogout).toHaveBeenCalledTimes(1)
  })
})
