import { render, screen, waitFor } from '@solidjs/testing-library'
import userEvent from '@testing-library/user-event'
import { Router, Route } from '@solidjs/router'
import { describe, expect, it, vi, beforeEach } from 'vitest'
import { AccountsPage } from './AccountsPage'
import * as api from '../api'
import * as AuthContextModule from '../context/AuthContext'

function renderPage(initialPath = '/accounts') {
  window.history.pushState({}, '', initialPath)
  return render(() => (
    <Router>
      <Route path="/accounts" component={AccountsPage} />
      <Route path="/accounts/groups/:masterId" component={() => <p>group page</p>} />
    </Router>
  ))
}

const master: api.Account = {
  id: 'm1',
  name: 'Master Account',
  role: 'master',
  broker: 'kite',
  brokerAccountId: 'ZX1234',
  masterId: null,
  cloneFactor: null,
  maxQtyPerOrder: null,
  enabled: true,
  active: true,
  status: 'ok',
}

const follower: api.Account = {
  id: 'f1',
  name: 'Follower Account',
  role: 'follower',
  broker: 'kite',
  brokerAccountId: 'ZY5678',
  masterId: 'm1',
  cloneFactor: '0.5',
  maxQtyPerOrder: 100,
  enabled: true,
  active: true,
  status: 'ok',
}

describe('AccountsPage', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
  })

  it('Groups tab (default) lists groups from getGroups; row click navigates to the group page', async () => {
    vi.spyOn(api, 'getGroups').mockResolvedValue([
      { id: 'g1', name: 'Group 1', masterId: 'm1', masterAccountId: 'ZX1234', broker: 'kite', followerCount: 1, status: 'ok' },
    ])
    vi.spyOn(api, 'getAccounts').mockResolvedValue([master])

    renderPage()

    expect(await screen.findByText('ZX1234')).toBeInTheDocument()
    const brokerLogo = screen.getByLabelText('Zerodha Kite')
    expect(brokerLogo).toHaveAttribute('data-tooltip', 'Zerodha Kite')
    expect(brokerLogo.querySelector('svg.broker-logo-svg')).not.toBeNull()

    await userEvent.click(screen.getByTestId('group-row'))
    expect(await screen.findByText('group page')).toBeInTheDocument()
  })

  it('Accounts tab lists accounts and Add Account opens an empty create drawer', async () => {
    vi.spyOn(api, 'getGroups').mockResolvedValue([])
    vi.spyOn(api, 'getAccounts').mockResolvedValue([master])

    renderPage()
    await userEvent.click(screen.getByRole('button', { name: 'Accounts' }))

    expect(await screen.findByText('ZX1234')).toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: 'Add Account' }))
    expect(screen.getByRole('dialog', { name: 'Add Account' })).toBeInTheDocument()
  })

  it('separates master and follower accounts into separate sections with headings', async () => {
    vi.spyOn(api, 'getGroups').mockResolvedValue([])
    vi.spyOn(api, 'getAccounts').mockResolvedValue([master, follower])

    renderPage('/accounts?tab=accounts')

    const masterHeading = await screen.findByRole('heading', { level: 2, name: 'Master Accounts' })
    const followerHeading = await screen.findByRole('heading', { level: 2, name: 'Follower Accounts' })
    expect(masterHeading).toBeInTheDocument()
    expect(followerHeading).toBeInTheDocument()

    const masterSection = masterHeading.closest('section')
    const followerSection = followerHeading.closest('section')
    expect(masterSection).not.toBeNull()
    expect(followerSection).not.toBeNull()

    // Master account row appears in Master section
    expect(masterSection).toHaveTextContent('ZX1234')
    expect(masterSection).not.toHaveTextContent('ZY5678')

    // Follower account row appears in Follower section
    expect(followerSection).toHaveTextContent('ZY5678')
    expect(followerSection).not.toHaveTextContent('ZX1234')
  })

  it('shows empty messages in respective sections when master or follower accounts are empty', async () => {
    vi.spyOn(api, 'getGroups').mockResolvedValue([])
    vi.spyOn(api, 'getAccounts').mockResolvedValue([master])

    renderPage('/accounts?tab=accounts')

    expect(await screen.findByRole('heading', { level: 2, name: 'Master Accounts' })).toBeInTheDocument()
    expect(screen.getByText('No follower accounts.')).toBeInTheDocument()
  })

  it('toggling active on an account calls patchAccount with toggled value and updates targeted account', async () => {
    vi.spyOn(api, 'getGroups').mockResolvedValue([])
    const getAccountsSpy = vi.spyOn(api, 'getAccounts').mockResolvedValue([master])
    const getAccountSpy = vi.spyOn(api, 'getAccount').mockResolvedValue({ ...master, active: false })
    const patchSpy = vi.spyOn(api, 'patchAccount').mockResolvedValue({ ...master, active: false })

    renderPage('/accounts?tab=accounts')
    await screen.findByText('ZX1234')

    const toggle = screen.getByRole('checkbox', { name: `Toggle active for ${master.name}` })
    expect(toggle).toBeChecked()

    await userEvent.click(toggle)
    expect(patchSpy).toHaveBeenCalledWith('m1', { active: false })
    await waitFor(() => expect(screen.getByText('Account deactivated successfully.')).toBeInTheDocument())
    expect(getAccountSpy).toHaveBeenCalledWith('m1')
    expect(getAccountsSpy).toHaveBeenCalledTimes(1)
    expect(toggle).not.toBeChecked()
  })

  it('deleting an account opens confirmation modal before calling deleteAccount and removes locally without refetching all', async () => {
    vi.spyOn(api, 'getGroups').mockResolvedValue([])
    const getAccountsSpy = vi.spyOn(api, 'getAccounts').mockResolvedValue([master])
    const deleteSpy = vi.spyOn(api, 'deleteAccount').mockResolvedValue(undefined)

    renderPage()
    await userEvent.click(screen.getByRole('button', { name: 'Accounts' }))
    await screen.findByText('ZX1234')

    await userEvent.click(screen.getByRole('button', { name: 'Delete' }))
    expect(deleteSpy).not.toHaveBeenCalled()

    await userEvent.click(screen.getByRole('button', { name: 'Confirm' }))
    expect(deleteSpy).toHaveBeenCalledWith('m1')
    await waitFor(() => expect(screen.getByText('Account deleted successfully.')).toBeInTheDocument())
    expect(getAccountsSpy).toHaveBeenCalledTimes(1)
    expect(screen.queryByText('ZX1234')).not.toBeInTheDocument()
  })

  it('removing follower from group opens confirmation modal before calling removeAccountFromGroup and updates targeted account', async () => {
    vi.spyOn(api, 'getGroups').mockResolvedValue([])
    const getAccountsSpy = vi.spyOn(api, 'getAccounts').mockResolvedValue([follower])
    const getAccountSpy = vi.spyOn(api, 'getAccount').mockResolvedValue({ ...follower, masterId: null, groupId: null, groupName: null })
    const removeSpy = vi.spyOn(api, 'removeAccountFromGroup').mockResolvedValue(undefined)

    renderPage()
    await userEvent.click(screen.getByRole('button', { name: 'Accounts' }))
    await screen.findByText('ZY5678')

    await userEvent.click(screen.getByRole('button', { name: 'Remove from group' }))
    expect(removeSpy).not.toHaveBeenCalled()

    await userEvent.click(screen.getByRole('button', { name: 'Confirm' }))
    expect(removeSpy).toHaveBeenCalledWith('f1')
    await waitFor(() => expect(screen.getByText('Removed from group successfully.')).toBeInTheDocument())
    expect(getAccountSpy).toHaveBeenCalledWith('f1')
    expect(getAccountsSpy).toHaveBeenCalledTimes(1)
  })

  it('opens Accounts tab directly when initial URL has ?tab=accounts and updates search params on toggle', async () => {
    vi.spyOn(api, 'getGroups').mockResolvedValue([])
    vi.spyOn(api, 'getAccounts').mockResolvedValue([master])

    renderPage('/accounts?tab=accounts')

    expect(await screen.findByText('ZX1234')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Add Account' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Accounts' })).toHaveAttribute('aria-pressed', 'true')
    expect(screen.getByRole('button', { name: 'Groups' })).toHaveAttribute('aria-pressed', 'false')

    await userEvent.click(screen.getByRole('button', { name: 'Groups' }))
    expect(screen.getByRole('button', { name: 'Groups' })).toHaveAttribute('aria-pressed', 'true')
    expect(screen.queryByRole('button', { name: 'Add Account' })).not.toBeInTheDocument()
    expect(window.location.search).toBe('')

    await userEvent.click(screen.getByRole('button', { name: 'Accounts' }))
    expect(screen.getByRole('button', { name: 'Accounts' })).toHaveAttribute('aria-pressed', 'true')
    expect(window.location.search).toBe('?tab=accounts')
  })

  it('clicking Edit button on a group opens EditGroupModal, and saving calls patchGroup and updates without navigating', async () => {
    const group = { id: 'g1', name: 'Alpha Group', masterId: 'm1', masterAccountId: 'ZX1234', broker: 'kite', followerCount: 1, status: 'ok' as const }
    vi.spyOn(api, 'getGroups').mockResolvedValue([group])
    vi.spyOn(api, 'getAccounts').mockResolvedValue([master])
    const patchSpy = vi.spyOn(api, 'patchGroup').mockResolvedValue({ status: 'ok' })

    renderPage()
    expect(await screen.findByText('Alpha Group')).toBeInTheDocument()

    const editBtn = screen.getByRole('button', { name: 'Edit' })
    expect(editBtn).toHaveAttribute('data-tooltip', 'Edit Group')
    expect(editBtn).toHaveAttribute('title', 'Edit Group')

    await userEvent.click(editBtn)
    expect(screen.getByRole('dialog', { name: 'Edit Group' })).toBeInTheDocument()
    expect(screen.queryByText('group page')).not.toBeInTheDocument()

    const nameInput = screen.getByPlaceholderText('e.g. Momentum Nifty')
    expect(nameInput).toHaveValue('Alpha Group')

    await userEvent.clear(nameInput)
    await userEvent.type(nameInput, 'Renamed Alpha')
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))

    expect(patchSpy).toHaveBeenCalledWith('g1', { name: 'Renamed Alpha', masterId: 'm1' })
    await waitFor(() => expect(screen.getByText('Group updated successfully.')).toBeInTheDocument())
    expect(screen.queryByRole('dialog', { name: 'Edit Group' })).not.toBeInTheDocument()
    expect(screen.queryByText('group page')).not.toBeInTheDocument()
  })

  it('clicking Delete button on a group opens confirmation modal, and confirming invokes deleteGroup without navigating', async () => {
    const group = { id: 'g1', name: 'Alpha Group', masterId: 'm1', masterAccountId: 'ZX1234', broker: 'kite', followerCount: 0, status: 'ok' as const }
    vi.spyOn(api, 'getGroups').mockResolvedValue([group])
    vi.spyOn(api, 'getAccounts').mockResolvedValue([master])
    const deleteSpy = vi.spyOn(api, 'deleteGroup').mockResolvedValue(undefined)

    renderPage()
    expect(await screen.findByText('Alpha Group')).toBeInTheDocument()

    const deleteBtn = screen.getByRole('button', { name: 'Delete' })
    expect(deleteBtn).toHaveAttribute('data-tooltip', 'Delete Group')
    expect(deleteBtn).toHaveAttribute('title', 'Delete Group')

    await userEvent.click(deleteBtn)
    expect(deleteSpy).not.toHaveBeenCalled()
    expect(screen.getByRole('dialog', { name: 'Confirm Delete group' })).toBeInTheDocument()
    expect(screen.queryByText('group page')).not.toBeInTheDocument()

    await userEvent.click(screen.getByRole('button', { name: 'Confirm' }))
    expect(deleteSpy).toHaveBeenCalledWith('g1', false)
    await waitFor(() => expect(screen.getByText('Group deleted successfully.')).toBeInTheDocument())
    expect(screen.queryByText('Alpha Group')).not.toBeInTheDocument()
    expect(screen.queryByText('group page')).not.toBeInTheDocument()
  })

  it('checking "Delete contained Accounts" checkbox passes deleteAccounts=true to deleteGroup', async () => {
    const group = { id: 'g1', name: 'Alpha Group', masterId: 'm1', masterAccountId: 'ZX1234', broker: 'kite', followerCount: 2, status: 'ok' as const }
    vi.spyOn(api, 'getGroups').mockResolvedValue([group])
    vi.spyOn(api, 'getAccounts').mockResolvedValue([master])
    const deleteSpy = vi.spyOn(api, 'deleteGroup').mockResolvedValue(undefined)

    renderPage()
    expect(await screen.findByText('Alpha Group')).toBeInTheDocument()

    const deleteBtn = screen.getByRole('button', { name: 'Delete' })
    await userEvent.click(deleteBtn)
    expect(screen.getByRole('dialog', { name: 'Confirm Delete group' })).toBeInTheDocument()

    const checkbox = screen.getByLabelText('Delete contained Accounts')
    expect(checkbox).not.toBeChecked()
    await userEvent.click(checkbox)
    expect(checkbox).toBeChecked()

    await userEvent.click(screen.getByRole('button', { name: 'Confirm' }))
    expect(deleteSpy).toHaveBeenCalledWith('g1', true)
    await waitFor(() => expect(screen.getByText('Group deleted successfully.')).toBeInTheDocument())
  })

  it('CreateGroupModal filters out already assigned master accounts', async () => {
    const unassignedMaster: api.Account = {
      ...master,
      id: 'm2',
      brokerAccountId: 'ZX5678',
      name: 'Unassigned Master',
    }
    vi.spyOn(api, 'getGroups').mockResolvedValue([
      { id: 'g1', name: 'Alpha Group', masterId: 'm1', masterAccountId: 'ZX1234', broker: 'kite', followerCount: 0, status: 'ok' },
    ])
    vi.spyOn(api, 'getAccounts').mockResolvedValue([master, unassignedMaster])

    renderPage()
    expect(await screen.findByText('Alpha Group')).toBeInTheDocument()

    await userEvent.click(screen.getByRole('button', { name: 'Create Group' }))
    expect(screen.getByRole('dialog', { name: 'Create Group' })).toBeInTheDocument()

    const select = screen.getByLabelText('Master Account')
    const options = Array.from(select.querySelectorAll('option')).map((o) => (o as HTMLOptionElement).value)
    expect(options).toContain('m2')
    expect(options).not.toContain('m1')
  })

  it('EditGroupModal surfaces 409 error when master swap is blocked by open positions', async () => {
    const group = { id: 'g1', name: 'Alpha Group', masterId: 'm1', masterAccountId: 'ZX1234', broker: 'kite', followerCount: 0, status: 'ok' as const }
    vi.spyOn(api, 'getGroups').mockResolvedValue([group])
    vi.spyOn(api, 'getAccounts').mockResolvedValue([master])
    vi.spyOn(api, 'patchGroup').mockRejectedValue(new Error('cannot swap master: master has open positions'))

    renderPage()
    expect(await screen.findByText('Alpha Group')).toBeInTheDocument()

    await userEvent.click(screen.getByRole('button', { name: 'Edit' }))
    expect(screen.getByRole('dialog', { name: 'Edit Group' })).toBeInTheDocument()

    await userEvent.click(screen.getByRole('button', { name: 'Save' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('cannot swap master: master has open positions')
    expect(screen.getByRole('dialog', { name: 'Edit Group' })).toBeInTheDocument()
  })

  it('newly added follower account displays group name instead of raw UUID immediately without refresh', async () => {
    const group = { id: 'g1', name: 'Alpha Group', masterId: 'm1', masterAccountId: 'ZX1234', broker: 'kite', followerCount: 0, status: 'ok' as const }
    vi.spyOn(api, 'getGroups').mockResolvedValue([group])
    vi.spyOn(api, 'getAccounts').mockResolvedValue([master])
    vi.spyOn(api, 'createAccount').mockResolvedValue({
      id: 'f99',
      name: 'New Follower',
      role: 'follower',
      broker: 'kite',
      brokerAccountId: 'ZY9999',
      groupId: 'g1',
      masterId: 'm1',
      cloneFactor: '1.0',
      maxQtyPerOrder: null,
      enabled: true,
      active: true,
      status: 'ok',
    })

    renderPage('/accounts?tab=accounts')
    expect(await screen.findByText('ZX1234')).toBeInTheDocument()

    await userEvent.click(screen.getByRole('button', { name: 'Add Account' }))
    expect(screen.getByRole('dialog', { name: 'Add Account' })).toBeInTheDocument()

    await userEvent.type(screen.getByLabelText('Name'), 'New Follower')
    await userEvent.type(screen.getByLabelText('Broker User ID'), 'ZY9999')
    await userEvent.type(screen.getByLabelText('API Key'), 'key')
    await userEvent.type(screen.getByLabelText('API Secret'), 'secret')
    await userEvent.type(screen.getByLabelText(/IP Address/), '192.168.1.50')
    await userEvent.selectOptions(screen.getByLabelText(/Group/), 'g1')

    await userEvent.click(screen.getByRole('button', { name: 'Save' }))

    await waitFor(() => expect(screen.getByText('Account created successfully.')).toBeInTheDocument())
    expect(screen.queryByRole('dialog', { name: 'Add Account' })).not.toBeInTheDocument()

    expect(await screen.findByText('New Follower')).toBeInTheDocument()
    expect(screen.getByText('Alpha Group')).toBeInTheDocument()
    expect(screen.queryByText('g1')).not.toBeInTheDocument()
  })

  it('renders top-left account quota donut chart and opens quota breakdown', async () => {
    vi.spyOn(AuthContextModule, 'useAuth').mockReturnValue({
      user: () => ({
        id: 'u1',
        email: 'trader@envoytrade.com',
        username: 'trader',
        name: 'Trader',
        role: 'user',
        maxIPs: 5,
        brokerIPLimits: { kite: 3, dhan: 2 },
      }),
      isLoading: () => false,
      isAuthenticated: () => true,
      login: vi.fn(),
      register: vi.fn(),
      acceptConsent: vi.fn(),
      logout: vi.fn(),
      refetchUser: vi.fn(),
      updateProfile: vi.fn(),
      updatePassword: vi.fn(),
    })
    vi.spyOn(api, 'getGroups').mockResolvedValue([])
    vi.spyOn(api, 'getAccounts').mockResolvedValue([master, follower])

    renderPage()

    expect(await screen.findByText('2 / 5')).toBeInTheDocument()
    expect(screen.getAllByText('Accounts').length).toBeGreaterThan(0)

    const triggerBtn = screen.getByRole('button', { name: /View Account Quota/i })
    await userEvent.click(triggerBtn)

    expect(await screen.findByRole('dialog', { name: /Account Quota Breakdown/i })).toBeInTheDocument()
    expect(screen.getByText('Zerodha Kite')).toBeInTheDocument()
    expect(screen.getByText('2 / 3')).toBeInTheDocument()
    expect(screen.getByText('Dhan')).toBeInTheDocument()
    expect(screen.getByText('0 / 2')).toBeInTheDocument()
  })

  it('on accounts tab, clicking role icon opens popover and selecting target role opens AccountDetailDrawer with switched role', async () => {
    vi.spyOn(api, 'getGroups').mockResolvedValue([])
    vi.spyOn(api, 'getAccounts').mockResolvedValue([master, follower])
    vi.spyOn(api, 'switchAccountRole').mockResolvedValue({ status: 'ok', role: 'master' })

    renderPage('?tab=accounts')
    expect(await screen.findByText('Master Accounts')).toBeInTheDocument()

    // Find role trigger for follower account
    const roleBtns = screen.getAllByRole('button', { name: /Switch role from follower/i })
    expect(roleBtns.length).toBeGreaterThan(0)

    // Click to open popover
    await userEvent.click(roleBtns[0])
    expect(await screen.findByRole('dialog', { name: 'Switch to Master' })).toBeInTheDocument()

    // Click popover button to switch
    const switchBtn = screen.getByRole('button', { name: 'Switch to Master' })
    await userEvent.click(switchBtn)

    // AccountDetailDrawer opens with role switched to master
    const drawer = screen.getByRole('dialog', { name: 'Edit Account' })
    expect(drawer).toBeInTheDocument()
    expect(screen.getByLabelText('Role')).toHaveValue('master')
  })
})
