import { Outlet, useNavigate } from 'react-router-dom'
import { Blocks, Bot, House, KeyRound, LayoutDashboard, Settings, Waypoints, Workflow } from 'lucide-react'
import { AppFrame, type PlaceGroup, type Section, type ShellPage } from '@brokoli/shell'
import { useFollowRuns, useNeedsYou } from './home/needsYou'

/*
 * Community navigation: eight places, grouped by what a person is doing,
 * the same shape as Enterprise's. Pages that belong together share one item
 * and a tab strip (SECTIONS below), each keeping its own address; Settings
 * and Help sit at the bottom. Search finds every page by its own name.
 */
const places = (needsYou: number): PlaceGroup[] => [
  {
    items: [
      { to: '/home', label: 'Home', icon: House, match: ['/home'], count: needsYou },
      { to: '/pipelines', label: 'Pipelines', icon: Workflow, match: ['/pipelines'] },
      { to: '/agents', label: 'Agents', icon: Bot, match: ['/agents'] },
    ],
  },
  {
    label: 'Observe',
    items: [
      { to: '/dashboard', label: 'Dashboard', icon: LayoutDashboard, match: ['/dashboard', '/calendar'] },
      { to: '/lineage', label: 'Lineage', icon: Waypoints, match: ['/lineage', '/dependencies'] },
    ],
  },
  {
    label: 'Connect',
    items: [
      { to: '/connections', label: 'Connections', icon: 'bk-connections', match: ['/connections'] },
      { to: '/variables', label: 'Secrets & variables', icon: KeyRound, match: ['/variables', '/secret-stores'] },
      { to: '/plugins', label: 'Integrations', icon: Blocks, match: ['/plugins', '/drivers'] },
    ],
  },
]

/** Pages that share an item, as tabs. */
const SECTIONS: Section[] = [
  { label: 'Dashboard', tabs: [{ to: '/dashboard', label: 'Overview' }, { to: '/calendar', label: 'Schedule' }] },
  { label: 'Lineage', tabs: [{ to: '/lineage', label: 'Datasets' }, { to: '/dependencies', label: 'Pipeline dependencies' }] },
  { label: 'Secrets & variables', tabs: [{ to: '/variables', label: 'Variables' }, { to: '/secret-stores', label: 'Secret stores' }] },
  { label: 'Integrations', tabs: [{ to: '/plugins', label: 'Plugins' }, { to: '/drivers', label: 'Drivers' }] },
]

/** Pages offered by search and the "g" shortcuts, each by its own name, with the letters they always had. */
const PAGES: ShellPage[] = [
  { to: '/home', label: 'Home', group: 'Home', key: 'h' },
  { to: '/pipelines', label: 'Pipelines', group: 'Pipelines', key: 'p' },
  { to: '/agents', label: 'Agents', group: 'Agents', key: 'e' },
  { to: '/dashboard', label: 'Dashboard', group: 'Observe', key: 'd' },
  { to: '/calendar', label: 'Schedule (calendar)', group: 'Observe', key: 'm' },
  { to: '/lineage', label: 'Lineage', group: 'Observe', key: 'l' },
  { to: '/dependencies', label: 'Pipeline dependencies', group: 'Observe', key: 'n' },
  { to: '/connections', label: 'Connections', group: 'Connect', key: 'c' },
  { to: '/variables', label: 'Variables', group: 'Connect', key: 'v' },
  { to: '/secret-stores', label: 'Secret stores', group: 'Connect' },
  { to: '/plugins', label: 'Plugins', group: 'Connect' },
  { to: '/drivers', label: 'Drivers', group: 'Connect' },
  { to: '/settings', label: 'Settings', group: 'Workspace', key: 's' },
  { to: '/api', label: 'API and CLI reference', group: 'Help', key: 'a' },
]

export function Shell() {
  const navigate = useNavigate()
  useFollowRuns()
  const needs = useNeedsYou()
  return (
    <AppFrame
      edition="Community"
      places={places(needs.ready ? needs.total : 0)}
      bottom={[{ to: '/settings', label: 'Settings', icon: Settings, match: ['/settings', '/api'] }]}
      help={[
        { id: 'api', label: 'API and CLI reference', onSelect: () => navigate('/api') },
        { id: 'docs', label: 'Documentation', hint: 'on GitHub', onSelect: () => window.open('https://github.com/Tnsor-Labs/brokoli/tree/main/docs', '_blank', 'noopener') },
      ]}
      sections={SECTIONS}
      pages={PAGES}
    >
      <Outlet />
    </AppFrame>
  )
}
