import { render, screen } from '@solidjs/testing-library'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'
import { AccountDetailDrawer, isCompatibleIP } from './AccountDetailDrawer'
import type { Account } from '../api'
import * as api from '../api'

const master: Account = {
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
  ip: null,
}
const follower: Account = {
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
  ip: '192.168.1.20',
}

const mockGroup: api.GroupSummary = {
  id: 'g1',
  name: 'Alpha Group',
  masterId: 'm1',
  masterAccountId: 'ZX1234',
  masterName: 'Master Account',
  broker: 'kite',
  followerCount: 0,
  status: 'ok',
}

describe('AccountDetailDrawer', () => {
  it('create mode, role=master: does not show group/cloneFactor/maxQtyPerOrder fields, submits createAccount', async () => {
    const onCreate = vi.fn().mockResolvedValue(undefined)
    render(() => (
      <AccountDetailDrawer open account={null} groups={[mockGroup]} onClose={vi.fn()} onCreate={onCreate} onSave={vi.fn()} />
    ))

    await userEvent.selectOptions(screen.getByLabelText('Role'), 'master')
    expect(screen.queryByLabelText('Clone Factor')).not.toBeInTheDocument()
    expect(screen.queryByLabelText(/Group/)).not.toBeInTheDocument()

    await userEvent.type(screen.getByLabelText('Broker User ID'), 'ZX9999')
    await userEvent.type(screen.getByLabelText('API Key'), 'key')
    await userEvent.type(screen.getByLabelText('API Secret'), 'secret')
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))

    expect(onCreate).toHaveBeenCalledWith(
      expect.objectContaining({ role: 'master', broker: 'kite', brokerAccountId: 'ZX9999', apiKey: 'key', apiSecret: 'secret' }),
    )
  })

  it('create mode, role=follower: defaults to None (Unassigned) group, allows creation without group', async () => {
    const onCreate = vi.fn().mockResolvedValue(undefined)
    render(() => (
      <AccountDetailDrawer open account={null} groups={[mockGroup]} onClose={vi.fn()} onCreate={onCreate} onSave={vi.fn()} />
    ))

    expect(screen.getByLabelText('Role')).toHaveValue('follower')
    const groupSelect = screen.getByLabelText(/Group/)
    expect(groupSelect).toBeInTheDocument()
    expect(groupSelect).toHaveValue('') // None (Unassigned)

    // When unassigned, cloneFactor and maxQty are hidden
    expect(screen.queryByLabelText('Clone Factor')).not.toBeInTheDocument()

    await userEvent.type(screen.getByLabelText('Broker User ID'), 'ZY9999')
    await userEvent.type(screen.getByLabelText('API Key'), 'key')
    await userEvent.type(screen.getByLabelText('API Secret'), 'secret')
    await userEvent.type(screen.getByLabelText(/IP Address/), '192.168.1.50')
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))

    expect(onCreate).toHaveBeenCalledWith(
      expect.objectContaining({
        role: 'follower', brokerAccountId: 'ZY9999', ip: '192.168.1.50',
      }),
    )
  })

  it('create mode, role=follower with group: shows GroupName (MasterName) format and submits groupId and optional maxQty', async () => {
    const onCreate = vi.fn().mockResolvedValue(undefined)
    render(() => (
      <AccountDetailDrawer open account={null} groups={[mockGroup]} onClose={vi.fn()} onCreate={onCreate} onSave={vi.fn()} />
    ))

    const groupSelect = screen.getByLabelText(/Group/)
    expect(screen.getByText('Alpha Group (Master Account)')).toBeInTheDocument()

    await userEvent.selectOptions(groupSelect, 'g1')
    expect(screen.getByLabelText('Clone Factor')).toHaveValue('1')

    await userEvent.type(screen.getByLabelText('Broker User ID'), 'ZY9999')
    await userEvent.type(screen.getByLabelText('API Key'), 'key')
    await userEvent.type(screen.getByLabelText('API Secret'), 'secret')
    await userEvent.type(screen.getByLabelText(/IP Address/), '192.168.1.50')
    await userEvent.clear(screen.getByLabelText('Clone Factor'))
    await userEvent.type(screen.getByLabelText('Clone Factor'), '0.5')
    await userEvent.type(screen.getByLabelText(/Max Qty\/Order/), '100')
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))

    expect(onCreate).toHaveBeenCalledWith(
      expect.objectContaining({
        role: 'follower', brokerAccountId: 'ZY9999', groupId: 'g1', cloneFactor: '0.5', maxQtyPerOrder: 100, ip: '192.168.1.50',
      }),
    )
  })

  it('edit mode: role is locked, submits only changed fields via onSave', async () => {
    const onSave = vi.fn().mockResolvedValue(undefined)
    const followerWithGroup: Account = { ...follower, groupId: 'g1' }
    render(() => (
      <AccountDetailDrawer open account={followerWithGroup} groups={[mockGroup]} onClose={vi.fn()} onCreate={vi.fn()} onSave={onSave} />
    ))

    expect(screen.getByLabelText('Role')).toBeDisabled()
    expect(screen.queryByLabelText('Status')).not.toBeInTheDocument()

    await userEvent.clear(screen.getByLabelText('Clone Factor'))
    await userEvent.type(screen.getByLabelText('Clone Factor'), '0.75')
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))

    expect(onSave).toHaveBeenCalledWith('f1', { cloneFactor: '0.75' })
  })

  it('edit mode: allows changing or detaching group', async () => {
    const onSave = vi.fn().mockResolvedValue(undefined)
    const followerWithGroup: Account = { ...follower, groupId: 'g1' }
    render(() => (
      <AccountDetailDrawer open account={followerWithGroup} groups={[mockGroup]} onClose={vi.fn()} onCreate={vi.fn()} onSave={onSave} />
    ))

    const groupSelect = screen.getByLabelText(/Group/)
    await userEvent.selectOptions(groupSelect, '') // detach
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))

    expect(onSave).toHaveBeenCalledWith('f1', { groupId: '' })
  })
  it('create mode, role=follower without IP: shows validation error', async () => {
    const onCreate = vi.fn().mockResolvedValue(undefined)
    render(() => (
      <AccountDetailDrawer open account={null} groups={[mockGroup]} onClose={vi.fn()} onCreate={onCreate} onSave={vi.fn()} />
    ))

    await userEvent.type(screen.getByLabelText('Broker User ID'), 'ZY9999')
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))

    expect(await screen.findByRole('alert')).toHaveTextContent('IP Address is required for follower accounts.')
    expect(onCreate).not.toHaveBeenCalled()
  })

  it('create mode, role=follower with invalid IP: shows validation error', async () => {
    const onCreate = vi.fn().mockResolvedValue(undefined)
    render(() => (
      <AccountDetailDrawer open account={null} groups={[mockGroup]} onClose={vi.fn()} onCreate={onCreate} onSave={vi.fn()} />
    ))

    await userEvent.type(screen.getByLabelText('Broker User ID'), 'ZY9999')
    await userEvent.type(screen.getByLabelText(/IP Address/), 'not-an-ip')
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))

    expect(await screen.findByRole('alert')).toHaveTextContent('Invalid IP Address: must be a valid IPv4 or IPv6 address.')
    expect(onCreate).not.toHaveBeenCalled()
  })

  it('create mode, role=master with optional valid IP: submits with ip', async () => {
    const onCreate = vi.fn().mockResolvedValue(undefined)
    render(() => (
      <AccountDetailDrawer open account={null} groups={[mockGroup]} onClose={vi.fn()} onCreate={onCreate} onSave={vi.fn()} />
    ))

    await userEvent.selectOptions(screen.getByLabelText('Role'), 'master')
    await userEvent.type(screen.getByLabelText('Broker User ID'), 'ZX9999')
    await userEvent.type(screen.getByLabelText(/IP Address/), '2001:db8::1')
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))

    expect(onCreate).toHaveBeenCalledWith(
      expect.objectContaining({ role: 'master', brokerAccountId: 'ZX9999', ip: '2001:db8::1' }),
    )
  })

  it('create mode, role=master with invalid IP: shows validation error', async () => {
    const onCreate = vi.fn().mockResolvedValue(undefined)
    render(() => (
      <AccountDetailDrawer open account={null} groups={[mockGroup]} onClose={vi.fn()} onCreate={onCreate} onSave={vi.fn()} />
    ))

    await userEvent.selectOptions(screen.getByLabelText('Role'), 'master')
    await userEvent.type(screen.getByLabelText('Broker User ID'), 'ZX9999')
    await userEvent.type(screen.getByLabelText(/IP Address/), '999.999.999.999')
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))

    expect(await screen.findByRole('alert')).toHaveTextContent('Invalid IP Address: must be a valid IPv4 or IPv6 address.')
    expect(onCreate).not.toHaveBeenCalled()
  })

  it('create mode, broker=kite: shows validation error when API secret is 31 characters', async () => {
    const onCreate = vi.fn().mockResolvedValue(undefined)
    render(() => (
      <AccountDetailDrawer open account={null} groups={[mockGroup]} onClose={vi.fn()} onCreate={onCreate} onSave={vi.fn()} />
    ))

    await userEvent.selectOptions(screen.getByLabelText('Role'), 'master')
    await userEvent.type(screen.getByLabelText('Broker User ID'), 'ZX9999')
    await userEvent.type(screen.getByLabelText('API Key'), 'key1234567890123')
    await userEvent.type(screen.getByLabelText('API Secret'), '1234567890123456789012345678901') // 31 chars
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))

    expect(await screen.findByRole('alert')).toHaveTextContent('Zerodha API Secret must be exactly 32 characters (currently 31 characters).')
    expect(onCreate).not.toHaveBeenCalled()
  })

  it('edit mode: role is locked, submits changed IP and cloneFactor via onSave', async () => {
    const onSave = vi.fn().mockResolvedValue(undefined)
    render(() => (
      <AccountDetailDrawer open account={follower} groups={[mockGroup]} onClose={vi.fn()} onCreate={vi.fn()} onSave={onSave} />
    ))

    await userEvent.clear(screen.getByLabelText(/IP Address/))
    await userEvent.type(screen.getByLabelText(/IP Address/), '10.0.0.99')
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))

    expect(onSave).toHaveBeenCalledWith('f1', { ip: '10.0.0.99' })
  })

  it('edit mode: API Key and API Secret are editable and prefilled with existing values', async () => {
    const accountWithCreds: Account = {
      ...master,
      apiKey: 'current-key',
      apiSecret: 'current-secret',
    }
    const onSave = vi.fn().mockResolvedValue(undefined)
    render(() => (
      <AccountDetailDrawer open account={accountWithCreds} groups={[mockGroup]} onClose={vi.fn()} onCreate={vi.fn()} onSave={onSave} />
    ))

    const apiKeyInput = screen.getByLabelText('API Key')
    const apiSecretInput = screen.getByLabelText('API Secret')

    expect(apiKeyInput).not.toBeDisabled()
    expect(apiSecretInput).not.toBeDisabled()
    expect(apiKeyInput).toHaveValue('current-key')
    expect(apiSecretInput).toHaveValue('current-secret')

    await userEvent.clear(apiKeyInput)
    await userEvent.type(apiKeyInput, 'new-api-key')
    await userEvent.clear(apiSecretInput)
    await userEvent.type(apiSecretInput, 'new-api-secret')
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))

    expect(onSave).toHaveBeenCalledWith('m1', {
      apiKey: 'new-api-key',
      apiSecret: 'new-api-secret',
    })
  })

  it('create mode: submits password and totpSecret', async () => {
    const onCreate = vi.fn().mockResolvedValue(undefined)
    render(() => (
      <AccountDetailDrawer open account={null} groups={[mockGroup]} onClose={vi.fn()} onCreate={onCreate} onSave={vi.fn()} />
    ))

    await userEvent.selectOptions(screen.getByLabelText('Role'), 'master')
    await userEvent.type(screen.getByLabelText('Broker User ID'), 'ZX9999')
    await userEvent.type(screen.getByLabelText('API Key'), 'key')
    await userEvent.type(screen.getByLabelText('API Secret'), 'secret')
    await userEvent.type(screen.getByLabelText('Password (Kite Login)'), 'secret_pass_123')
    await userEvent.type(screen.getByLabelText('TOTP Secret Key'), 'TOTPSECRET123')
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))

    expect(onCreate).toHaveBeenCalledWith(
      expect.objectContaining({
        password: 'secret_pass_123',
        totpSecret: 'TOTPSECRET123',
      }),
    )
  })

  it('edit mode: displays auth-error banner when authStatus is error', () => {
    const authErrorAccount: Account = {
      ...master,
      authStatus: 'error',
      authError: 'Invalid 2FA TOTP code',
    }
    render(() => (
      <AccountDetailDrawer open account={authErrorAccount} groups={[]} onClose={vi.fn()} onCreate={vi.fn()} onSave={vi.fn()} />
    ))

    expect(screen.getByRole('alert')).toHaveTextContent('Authentication required: Invalid 2FA TOTP code')
  })

  it('shows Kotak Neo specific MPIN and TOTP reconnection message when broker=kotakneo and authStatus=error', () => {
    const kotakErrorAccount: Account = {
      ...master,
      broker: 'kotakneo',
      authStatus: 'error',
      authError: 'Invalid MPIN or TOTP',
    }
    render(() => (
      <AccountDetailDrawer open account={kotakErrorAccount} groups={[]} onClose={vi.fn()} onCreate={vi.fn()} onSave={vi.fn()} />
    ))

    const alert = screen.getByRole('alert')
    expect(alert).toHaveTextContent('Authentication required: Invalid MPIN or TOTP')
    expect(alert).toHaveTextContent('Please re-enter your Kotak Neo MPIN and TOTP secret below to reconnect.')
  })

  it('create mode, role=follower with available proxy IPs: auto-assigns IPv6, and switches to IPv4 on dropdown select', async () => {
    vi.spyOn(api, 'fetchAvailableProxyIPs').mockResolvedValue({
      ipv4: [
        {
          ipAddress: '148.113.41.42',
          ipType: 'ipv4',
          host: 'dc46-mum-01.algoip.in',
          port: 443,
          validFrom: '',
          validUntil: '',
          plan: 'QUARTERLY',
        },
      ],
      ipv6: [
        {
          ipAddress: '2402:1f00:8302:91e6:6d08:9249:eca8:8252',
          ipType: 'ipv6',
          host: 'dc46-mum-01.algoip.in',
          port: 443,
          validFrom: '',
          validUntil: '',
          plan: 'QUARTERLY',
        },
      ],
    })

    render(() => (
      <AccountDetailDrawer open account={null} groups={[mockGroup]} onClose={vi.fn()} onCreate={vi.fn()} onSave={vi.fn()} />
    ))

    // Wait for async fetch to populate IP (defaults to IPv6)
    const ipInput = await screen.findByLabelText(/IP Address/)
    const ipTypeSelect = screen.getByLabelText('IP Type')
    expect(ipTypeSelect).toHaveValue('ipv6')
    expect(ipInput).toHaveValue('2402:1f00:8302:91e6:6d08:9249:eca8:8252')

    // Switch to IPv4
    await userEvent.selectOptions(ipTypeSelect, 'ipv4')
    expect(ipInput).toHaveValue('148.113.41.42')
  })

  it('create mode, switching role from master to follower defaults to IPv6 when both IPv4 and IPv6 are available', async () => {
    vi.spyOn(api, 'fetchAvailableProxyIPs').mockResolvedValue({
      ipv4: [
        {
          ipAddress: '148.113.41.42',
          ipType: 'ipv4',
          host: 'dc46-mum-01.algoip.in',
          port: 443,
          validFrom: '',
          validUntil: '',
          plan: 'QUARTERLY',
        },
      ],
      ipv6: [
        {
          ipAddress: '2402:1f00:8302:91e6:6d08:9249:eca8:8252',
          ipType: 'ipv6',
          host: 'dc46-mum-01.algoip.in',
          port: 443,
          validFrom: '',
          validUntil: '',
          plan: 'QUARTERLY',
        },
      ],
    })

    render(() => (
      <AccountDetailDrawer open account={null} groups={[mockGroup]} initialRoleOverride="master" onClose={vi.fn()} onCreate={vi.fn()} onSave={vi.fn()} />
    ))

    const ipTypeSelect = screen.getByLabelText('IP Type')
    expect(ipTypeSelect).toHaveValue('na')

    await userEvent.selectOptions(screen.getByLabelText('Role'), 'follower')
    expect(ipTypeSelect).toHaveValue('ipv6')
    expect(screen.getByLabelText(/IP Address/)).toHaveValue('2402:1f00:8302:91e6:6d08:9249:eca8:8252')
  })

  it('create mode, role=master: shows NA option in IP Type and sets IP to empty', async () => {
    vi.spyOn(api, 'fetchAvailableProxyIPs').mockResolvedValue({
      ipv4: [{ ipAddress: '148.113.41.42', ipType: 'ipv4', host: 'dc46-mum-01.algoip.in', port: 443, validFrom: '', validUntil: '', plan: 'QUARTERLY' }],
      ipv6: [],
    })

    render(() => (
      <AccountDetailDrawer open account={null} groups={[]} onClose={vi.fn()} onCreate={vi.fn()} onSave={vi.fn()} />
    ))

    await userEvent.selectOptions(screen.getByLabelText('Role'), 'master')
    const ipTypeSelect = screen.getByLabelText('IP Type')
    expect(ipTypeSelect).toHaveValue('na')

    const ipInput = screen.getByLabelText(/IP Address/)
    expect(ipInput).toHaveValue('')

    // Selecting IPv4 sets the available IPv4
    // Selecting NA clears it
    await userEvent.selectOptions(ipTypeSelect, 'na')
    expect(ipInput).toHaveValue('')
  })

  it('create mode, broker=dhan: does not show API Key or API Secret, shows Dhan Client ID and Access Token, submits without apiKey/apiSecret', async () => {
    const onCreate = vi.fn().mockResolvedValue(undefined)
    render(() => (
      <AccountDetailDrawer open account={null} groups={[mockGroup]} onClose={vi.fn()} onCreate={onCreate} onSave={vi.fn()} />
    ))

    // Select Dhan broker
    await userEvent.selectOptions(screen.getByLabelText('Broker'), 'dhan')
    expect(screen.queryByLabelText('API Key')).not.toBeInTheDocument()
    expect(screen.queryByLabelText('API Secret')).not.toBeInTheDocument()
    expect(screen.queryByLabelText('Password (Kite Login)')).not.toBeInTheDocument()
    expect(screen.queryByLabelText('TOTP Secret Key')).not.toBeInTheDocument()

    expect(screen.getByLabelText('Dhan Client ID')).toBeInTheDocument()
    expect(screen.getByLabelText('Access Token (JWT)')).toBeInTheDocument()

    await userEvent.selectOptions(screen.getByLabelText('Role'), 'master')
    await userEvent.type(screen.getByLabelText('Dhan Client ID'), '1000000001')
    await userEvent.type(screen.getByLabelText('Access Token (JWT)'), 'dhan-jwt-token-123')
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))

    expect(onCreate).toHaveBeenCalledWith({
      name: '1000000001',
      role: 'master',
      broker: 'dhan',
      brokerAccountId: '1000000001',
      accessToken: 'dhan-jwt-token-123',
    })
  })

  it('filters and prioritizes broker-specialized proxy IPs over unrestricted IPs and allows pool selection', async () => {
    vi.spyOn(api, 'fetchAvailableProxyIPs').mockResolvedValue({
      ipv4: [
        {
          ipAddress: '10.0.0.1',
          ipType: 'ipv4',
          host: 'host1',
          port: 443,
          validFrom: '',
          validUntil: '',
          plan: 'MONTHLY',
          whitelistedBrokers: '', // All brokers / unrestricted (listed first in API)
        },
        {
          ipAddress: '10.0.0.2',
          ipType: 'ipv4',
          host: 'host2',
          port: 443,
          validFrom: '',
          validUntil: '',
          plan: 'MONTHLY',
          whitelistedBrokers: 'Zerodha', // Zerodha specialized
        },
        {
          ipAddress: '10.0.0.3',
          ipType: 'ipv4',
          host: 'host3',
          port: 443,
          validFrom: '',
          validUntil: '',
          plan: 'MONTHLY',
          whitelistedBrokers: 'Dhan', // Dhan specialized
        },
      ],
      ipv6: [],
    })

    // 1. By default broker is 'kite'. Should prioritize 10.0.0.2 (Zerodha specialized) over 10.0.0.1 (unrestricted)
    render(() => (
      <AccountDetailDrawer open account={null} groups={[mockGroup]} onClose={vi.fn()} onCreate={vi.fn()} onSave={vi.fn()} />
    ))

    const ipInput = await screen.findByLabelText(/IP Address/)
    expect(ipInput).toHaveValue('10.0.0.2')
    expect(ipInput).not.toHaveAttribute('list')

    // Confirm NO separate selector is rendered and NO native datalist
    expect(screen.queryByLabelText('Available Proxy IPs')).not.toBeInTheDocument()
    expect(document.getElementById('available-proxy-ips')).toBeNull()

    // 2. Open custom themed dropdown via toggle button
    const toggleBtn = screen.getByRole('button', { name: 'Toggle IP dropdown' })
    expect(toggleBtn).toBeInTheDocument()
    await userEvent.click(toggleBtn)

    const listbox = screen.getByRole('listbox', { name: 'Compatible Proxy IPs' })
    expect(listbox).toBeInTheDocument()

    const options = Array.from(listbox.querySelectorAll('[role="option"]'))
    expect(options.length).toBe(2)
    expect(options[0]).toHaveTextContent('10.0.0.2')
    expect(options[0]).toHaveTextContent('Zerodha Specialized')
    expect(options[1]).toHaveTextContent('10.0.0.1')
    expect(options[1]).toHaveTextContent('All Brokers')

    // Click 10.0.0.1 from the custom dropdown
    await userEvent.click(options[1])
    expect(ipInput).toHaveValue('10.0.0.1')
    expect(screen.queryByRole('listbox')).not.toBeInTheDocument()

    // 3. Switch broker to Dhan: should auto-switch to 10.0.0.3 (Dhan specialized), excluding 10.0.0.2 (Zerodha)
    await userEvent.selectOptions(screen.getByLabelText('Broker'), 'dhan')
    expect(ipInput).toHaveValue('10.0.0.3')

    // Reopen dropdown to verify Dhan options
    await userEvent.click(toggleBtn)
    const dhanListbox = screen.getByRole('listbox', { name: 'Compatible Proxy IPs' })
    const dhanOptions = Array.from(dhanListbox.querySelectorAll('[role="option"]'))
    expect(dhanOptions.length).toBe(2)
    expect(dhanOptions[0]).toHaveTextContent('10.0.0.3')
    expect(dhanOptions[0]).toHaveTextContent('Dhan Specialized')
    expect(dhanOptions[1]).toHaveTextContent('10.0.0.1')
    expect(dhanOptions[1]).toHaveTextContent('All Brokers')

    // Press Escape to close dropdown
    await userEvent.keyboard('{Escape}')
    expect(screen.queryByRole('listbox')).not.toBeInTheDocument()
  })

  it('prioritizes Kotak Neo specialized proxy IP over unrestricted IPs when broker is kotakneo', async () => {
    vi.spyOn(api, 'fetchAvailableProxyIPs').mockResolvedValue({
      ipv4: [
        {
          ipAddress: '10.0.0.1',
          ipType: 'ipv4',
          host: 'host1',
          port: 443,
          validFrom: '',
          validUntil: '',
          plan: 'MONTHLY',
          whitelistedBrokers: '', // unrestricted
        },
        {
          ipAddress: '10.0.0.9',
          ipType: 'ipv4',
          host: 'host9',
          port: 443,
          validFrom: '',
          validUntil: '',
          plan: 'MONTHLY',
          whitelistedBrokers: 'Kotak', // Kotak specialized
        },
      ],
      ipv6: [],
    })

    render(() => (
      <AccountDetailDrawer open account={null} groups={[mockGroup]} onClose={vi.fn()} onCreate={vi.fn()} onSave={vi.fn()} />
    ))

    // Switch broker to Kotak Neo
    await userEvent.selectOptions(screen.getByLabelText('Broker'), 'kotakneo')

    const ipInput = await screen.findByLabelText(/IP Address/)
    expect(ipInput).toHaveValue('10.0.0.9')

    // Open dropdown to check specialized badge
    const toggleBtn = screen.getByRole('button', { name: 'Toggle IP dropdown' })
    await userEvent.click(toggleBtn)

    const listbox = screen.getByRole('listbox', { name: 'Compatible Proxy IPs' })
    const options = Array.from(listbox.querySelectorAll('[role="option"]'))
    expect(options[0]).toHaveTextContent('10.0.0.9')
    expect(options[0]).toHaveTextContent('Kotak Specialized')
  })

  it('auto-switches follower from IPv4 to IPv6 when switching to Kotak Neo with only IPv6 specialized IP in pool', async () => {
    vi.spyOn(api, 'fetchAvailableProxyIPs').mockResolvedValue({
      ipv4: [
        {
          ipAddress: '148.113.41.51',
          ipType: 'ipv4',
          host: 'host1',
          port: 443,
          validFrom: '',
          validUntil: '',
          plan: 'MONTHLY',
          whitelistedBrokers: 'Zerodha',
        },
      ],
      ipv6: [
        {
          ipAddress: '2401:c080:2400:16b8:7c15:2ea3:64b6:5a00',
          ipType: 'ipv6',
          host: 'dc6-mum-01.algoip.in',
          port: 443,
          validFrom: '',
          validUntil: '',
          plan: 'QUARTERLY',
          whitelistedBrokers: 'Kotak',
        },
      ],
    })

    render(() => (
      <AccountDetailDrawer open account={null} groups={[mockGroup]} onClose={vi.fn()} onCreate={vi.fn()} onSave={vi.fn()} />
    ))

    // Initial follower defaults to Kite and IPv4
    const ipInput = await screen.findByLabelText(/IP Address/)
    expect(ipInput).toHaveValue('148.113.41.51')

    // Switch broker to Kotak Neo
    await userEvent.selectOptions(screen.getByLabelText('Broker'), 'kotakneo')

    // Expect follower to auto-switch to IPv6 and assign Kotak IPv6 address
    expect(screen.getByLabelText('IP Type')).toHaveValue('ipv6')
    expect(screen.getByLabelText(/IP Address/)).toHaveValue('2401:c080:2400:16b8:7c15:2ea3:64b6:5a00')

    // Open dropdown to check specialized badge
    const toggleBtn = screen.getByRole('button', { name: 'Toggle IP dropdown' })
    await userEvent.click(toggleBtn)

    const listbox = screen.getByRole('listbox', { name: 'Compatible Proxy IPs' })
    const options = Array.from(listbox.querySelectorAll('[role="option"]'))
    expect(options[0]).toHaveTextContent('2401:c080:2400:16b8:7c15:2ea3:64b6:5a00')
    expect(options[0]).toHaveTextContent('Kotak Specialized')
  })

  it('preserves master account IP flow without auto-assignment when selecting Kotak Neo', async () => {
    vi.spyOn(api, 'fetchAvailableProxyIPs').mockResolvedValue({
      ipv4: [
        {
          ipAddress: '148.113.41.51',
          ipType: 'ipv4',
          host: 'host1',
          port: 443,
          validFrom: '',
          validUntil: '',
          plan: 'MONTHLY',
          whitelistedBrokers: 'Zerodha',
        },
      ],
      ipv6: [
        {
          ipAddress: '2401:c080:2400:16b8:7c15:2ea3:64b6:5a00',
          ipType: 'ipv6',
          host: 'dc6-mum-01.algoip.in',
          port: 443,
          validFrom: '',
          validUntil: '',
          plan: 'QUARTERLY',
          whitelistedBrokers: 'Kotak',
        },
      ],
    })

    render(() => (
      <AccountDetailDrawer open account={null} groups={[mockGroup]} onClose={vi.fn()} onCreate={vi.fn()} onSave={vi.fn()} />
    ))

    // Switch Role to Master
    await userEvent.selectOptions(screen.getByLabelText('Role'), 'master')

    // Master IP flow must remain untouched: IP Type is 'na' and IP is empty
    expect(screen.getByLabelText('IP Type')).toHaveValue('na')
    expect(screen.getByLabelText(/IP Address/)).toHaveValue('')

    // Switch broker to Kotak Neo
    await userEvent.selectOptions(screen.getByLabelText('Broker'), 'kotakneo')

    // Master account remains untouched (no auto-assignment to proxy IP)
    expect(screen.getByLabelText('IP Type')).toHaveValue('na')
    expect(screen.getByLabelText(/IP Address/)).toHaveValue('')
  })

  it('falls back to unrestricted IP when no specialized IP exists for the broker', async () => {
    vi.spyOn(api, 'fetchAvailableProxyIPs').mockResolvedValue({
      ipv4: [
        {
          ipAddress: '10.0.0.1',
          ipType: 'ipv4',
          host: 'host1',
          port: 443,
          validFrom: '',
          validUntil: '',
          plan: 'MONTHLY',
          whitelistedBrokers: '', // Only unrestricted IP available
        },
      ],
      ipv6: [],
    })

    render(() => (
      <AccountDetailDrawer open account={null} groups={[mockGroup]} onClose={vi.fn()} onCreate={vi.fn()} onSave={vi.fn()} />
    ))

    const ipInput = await screen.findByLabelText(/IP Address/)
    expect(ipInput).toHaveValue('10.0.0.1')
  })

  it('strictly excludes other brokers specialized IPs and shows pool warning when none compatible', async () => {
    vi.spyOn(api, 'fetchAvailableProxyIPs').mockResolvedValue({
      ipv4: [
        {
          ipAddress: '10.0.0.3',
          ipType: 'ipv4',
          host: 'host3',
          port: 443,
          validFrom: '',
          validUntil: '',
          plan: 'MONTHLY',
          whitelistedBrokers: 'Dhan', // Only Dhan specialized IP available
        },
      ],
      ipv6: [],
    })

    // Create mode with broker='kite'
    render(() => (
      <AccountDetailDrawer open account={null} groups={[mockGroup]} onClose={vi.fn()} onCreate={vi.fn()} onSave={vi.fn()} />
    ))

    const ipInput = await screen.findByLabelText(/IP Address/)
    expect(ipInput).toHaveValue('')
    expect(screen.getByText('No available IPV6 address in proxy pool.')).toBeInTheDocument()
  })

  it('shows full quota exhausted block state when global account quota is reached', async () => {
    const onClose = vi.fn()
    render(() => (
      <AccountDetailDrawer
        open
        account={null}
        groups={[mockGroup]}
        existingAccounts={[master, follower]}
        maxAccounts={2}
        onClose={onClose}
        onCreate={vi.fn()}
        onSave={vi.fn()}
      />
    ))

    expect(screen.getByText('Account Quota Exhausted')).toBeInTheDocument()
    expect(screen.getByText(/You have reached the maximum allowed accounts for your plan \(2 accounts used\)/i)).toBeInTheDocument()
    // Must NOT state IP anywhere
    expect(screen.queryByLabelText(/IP Address/i)).not.toBeInTheDocument()
    expect(screen.queryByLabelText(/API Key/i)).not.toBeInTheDocument()

    const closeBtn = screen.getByRole('button', { name: /Close Drawer/i })
    await userEvent.click(closeBtn)
    expect(onClose).toHaveBeenCalled()
  })

  it('shows broker-specific quota exhausted alert and hides IP section, but restores when switching broker', async () => {
    vi.spyOn(api, 'fetchAvailableProxyIPs').mockResolvedValue({
      ipv4: [{ ipAddress: '10.0.0.1', ipType: 'ipv4', host: 'h1', port: 443, validFrom: '', validUntil: '', plan: 'P', whitelistedBrokers: '' }],
      ipv6: [],
    })

    render(() => (
      <AccountDetailDrawer
        open
        account={null}
        groups={[mockGroup]}
        existingAccounts={[master]} // 1 kite account already used
        maxAccounts={5}
        brokerLimits={{ kite: 1, dhan: 2 }} // kite limit reached (1/1), dhan free (0/2)
        onClose={vi.fn()}
        onCreate={vi.fn()}
        onSave={vi.fn()}
      />
    ))

    // Default broker is kite -> exhausted
    expect(screen.getByText(/Account quota for Zerodha Kite is exhausted \(1 accounts used\)/i)).toBeInTheDocument()
    expect(screen.queryByLabelText(/IP Address/i)).not.toBeInTheDocument()
    const submitBtn = screen.getByRole('button', { name: /Account Quota Exhausted/i })
    expect(submitBtn).toBeDisabled()

    // Switch broker to Dhan
    await userEvent.selectOptions(screen.getByLabelText('Broker'), 'dhan')

    // Warning cleared, IP section restored, submit enabled
    expect(screen.queryByText(/Account quota for Zerodha Kite is exhausted/i)).not.toBeInTheDocument()
    expect(await screen.findByLabelText(/IP Address/i)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /^Save$/i })).not.toBeDisabled()
  })

  it('allows broker creation using generalist capacity when dedicated limit is reached', async () => {
    vi.spyOn(api, 'fetchAvailableProxyIPs').mockResolvedValue({
      ipv4: [{ ipAddress: '10.0.0.1', ipType: 'ipv4', host: 'h1', port: 443, validFrom: '', validUntil: '', plan: 'P', whitelistedBrokers: '' }],
      ipv6: [],
    })

    render(() => (
      <AccountDetailDrawer
        open
        account={null}
        groups={[mockGroup]}
        existingAccounts={[master]} // 1 kite account already used
        maxAccounts={5}
        brokerLimits={{ kite: 1, dhan: 1, general: 1 }} // kite dedicated reached (1/1), but general has 1 available!
        onClose={vi.fn()}
        onCreate={vi.fn()}
        onSave={vi.fn()}
      />
    ))

    // Default broker is kite: dedicated 1/1 is used, but generalist 1 is available -> NOT exhausted!
    expect(screen.queryByText(/Account quota for Zerodha Kite is exhausted/i)).not.toBeInTheDocument()
    expect(await screen.findByLabelText(/IP Address/i)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /^Save$/i })).not.toBeDisabled()
  })

  it('shows full quota exhausted block state when user has 0 IP allocation', async () => {
    render(() => (
      <AccountDetailDrawer
        open
        account={null}
        groups={[mockGroup]}
        existingAccounts={[]}
        maxAccounts={0} // newly created user with 0 quota
        onClose={vi.fn()}
        onCreate={vi.fn()}
        onSave={vi.fn()}
      />
    ))

    expect(screen.getByText('Account Quota Exhausted')).toBeInTheDocument()
    expect(screen.getByText(/You have reached the maximum allowed accounts for your plan \(0 accounts used\)/i)).toBeInTheDocument()
    expect(screen.queryByLabelText(/IP Address/i)).not.toBeInTheDocument()
  })

  it('allows account creation when maxAccounts is -1 (unlimited)', async () => {
    render(() => (
      <AccountDetailDrawer
        open
        account={null}
        groups={[mockGroup]}
        existingAccounts={[master, follower]}
        maxAccounts={-1} // unlimited
        brokerLimits={{ kite: 0, dhan: 0 }} // maxAccounts -1 unrestricts all types
        onClose={vi.fn()}
        onCreate={vi.fn()}
        onSave={vi.fn()}
      />
    ))

    expect(screen.queryByText('Account Quota Exhausted')).not.toBeInTheDocument()
    expect(screen.queryByText(/Account quota for .* is exhausted/i)).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: /^Save$/i })).toBeInTheDocument()
  })

  it('treats 0 individual broker quota as 0 IP (exhausted) when maxAccounts is positive and no general capacity exists', async () => {
    render(() => (
      <AccountDetailDrawer
        open
        account={null}
        groups={[mockGroup]}
        existingAccounts={[]}
        maxAccounts={5}
        brokerLimits={{ kite: 5, dhan: 0, general: 0 }}
        onClose={vi.fn()}
        onCreate={vi.fn()}
        onSave={vi.fn()}
      />
    ))

    // Default broker is kite (limit 5) -> NOT exhausted
    expect(screen.queryByText(/Account quota for Zerodha Kite is exhausted/i)).not.toBeInTheDocument()

    // Switch broker to Dhan (limit 0, general 0) -> 0 is 0 IP, exhausted!
    await userEvent.selectOptions(screen.getByLabelText('Broker'), 'dhan')

    expect(screen.getByText(/Account quota for Dhan is exhausted \(0 accounts used\)/i)).toBeInTheDocument()
    expect(screen.queryByLabelText(/IP Address/i)).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: /Account Quota Exhausted/i })).toBeDisabled()
  })

  it('when initialRoleOverride is provided, initializes role and shows confirmation modal on save', async () => {
    const switchSpy = vi.spyOn(api, 'switchAccountRole').mockResolvedValue({ status: 'ok', role: 'master' })
    const onRoleSwitched = vi.fn()
    const onClose = vi.fn()

    render(() => (
      <AccountDetailDrawer
        open
        account={follower}
        initialRoleOverride="master"
        groups={[mockGroup]}
        existingAccounts={[follower]}
        onClose={onClose}
        onCreate={vi.fn()}
        onSave={vi.fn()}
        onRoleSwitched={onRoleSwitched}
      />
    ))

    // Role is initialized to master due to initialRoleOverride
    expect(screen.getByLabelText('Role')).toHaveValue('master')

    // Submit save
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))

    // Confirmation dialog should be displayed explaining consequences
    const confirmModal = screen.getByRole('dialog', { name: 'Confirm Switch to Master' })
    expect(confirmModal).toBeInTheDocument()
    expect(screen.getByText(/Account will be detached from its current group/i)).toBeInTheDocument()

    // Confirm
    await userEvent.click(screen.getByRole('button', { name: 'Confirm' }))

    expect(switchSpy).toHaveBeenCalledWith(follower.id, {
      targetRole: 'master',
      releaseIp: false,
      ip: '192.168.1.20',
    })
    expect(onRoleSwitched).toHaveBeenCalled()
    expect(onClose).toHaveBeenCalled()
  })

  it('normalizes Angel One aliases in isCompatibleIP and does not leak kotak quota limits into Angel One', async () => {
    expect(isCompatibleIP('Angel One', 'angelone')).toBe(true)
    expect(isCompatibleIP('Angel One', 'angel')).toBe(true)
    expect(isCompatibleIP('angel-one', 'angelone')).toBe(true)
    expect(isCompatibleIP('angel_one', 'angelone')).toBe(true)
    expect(isCompatibleIP('Angel Broking', 'angelone')).toBe(true)
    expect(isCompatibleIP('angel-broking', 'angelone')).toBe(true)
    expect(isCompatibleIP('angel_broking', 'angelone')).toBe(true)
    expect(isCompatibleIP('angelbroking', 'angelone')).toBe(true)

    render(() => (
      <AccountDetailDrawer
        open
        account={null}
        groups={[mockGroup]}
        existingAccounts={[]}
        maxAccounts={5}
        brokerLimits={{ kite: 2, kotak: 3, general: 0 }}
        onClose={vi.fn()}
        onCreate={vi.fn()}
        onSave={vi.fn()}
      />
    ))

    await userEvent.selectOptions(screen.getByLabelText('Broker'), 'angelone')

    expect(screen.getByText(/Account quota for Angel One is exhausted \(0 accounts used\)/i)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /Account Quota Exhausted/i })).toBeDisabled()
  })

  it('create mode, broker=angelone: hides API Secret, renders Angel One Client Code and SmartAPI API Key, submits without apiSecret', async () => {
    const onCreate = vi.fn().mockResolvedValue(undefined)
    render(() => (
      <AccountDetailDrawer
        open
        account={null}
        groups={[mockGroup]}
        existingAccounts={[]}
        onClose={vi.fn()}
        onCreate={onCreate}
        onSave={vi.fn()}
      />
    ))

    await userEvent.selectOptions(screen.getByLabelText('Broker'), 'angelone')
    await userEvent.selectOptions(screen.getByLabelText('Role'), 'master')

    expect(screen.getByLabelText('Angel One Client Code')).toBeInTheDocument()
    expect(screen.getByLabelText('SmartAPI API Key')).toBeInTheDocument()
    expect(screen.getByLabelText('Password / PIN (Angel One)')).toBeInTheDocument()
    expect(screen.getByLabelText('TOTP Secret Key')).toBeInTheDocument()
    expect(screen.queryByLabelText(/SmartAPI Secret Key/i)).not.toBeInTheDocument()
    expect(screen.queryByLabelText('API Secret')).not.toBeInTheDocument()

    await userEvent.type(screen.getByLabelText('Angel One Client Code'), 'AACO656514')
    await userEvent.type(screen.getByLabelText('SmartAPI API Key'), 'eQm424m9')
    await userEvent.type(screen.getByLabelText('Password / PIN (Angel One)'), '1206')
    await userEvent.type(screen.getByLabelText('TOTP Secret Key'), 'OBU7SY4CRFJ34GPQVUBWDPNOZI')

    await userEvent.click(screen.getByRole('button', { name: 'Save' }))

    expect(onCreate).toHaveBeenCalledWith({
      name: 'AACO656514',
      role: 'master',
      broker: 'angelone',
      brokerAccountId: 'AACO656514',
      apiKey: 'eQm424m9',
      password: '1206',
      totpSecret: 'OBU7SY4CRFJ34GPQVUBWDPNOZI',
    })
  })

  it('create mode, broker=angelone follower: auto-assigns Angel Broking whitelisted IPv6 proxy', async () => {
    vi.spyOn(api, 'fetchAvailableProxyIPs').mockResolvedValue({
      ipv4: [],
      ipv6: [
        {
          ipAddress: '2401:c080:2400:16b8:609f:1239:b900:5ff4',
          ipType: 'ipv6',
          host: 'dc6-mum-01.algoip.in',
          port: 443,
          whitelistedBrokers: 'Angel Broking',
          validFrom: '',
          validUntil: '',
          plan: 'QUARTERLY',
        },
      ],
    })

    render(() => (
      <AccountDetailDrawer
        open
        account={null}
        groups={[mockGroup]}
        existingAccounts={[]}
        onClose={vi.fn()}
        onCreate={vi.fn()}
        onSave={vi.fn()}
      />
    ))

    await userEvent.selectOptions(screen.getByLabelText('Broker'), 'angelone')

    const ipInput = await screen.findByLabelText(/IP Address/)
    await vi.waitFor(() => {
      expect(ipInput).toHaveValue('2401:c080:2400:16b8:609f:1239:b900:5ff4')
    })
  })
})

