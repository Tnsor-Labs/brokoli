import type { ReactNode } from 'react'
import { NavLink, useLocation } from 'react-router-dom'
import { CircleHelp, PanelLeftClose, PanelLeftOpen, Search, type LucideIcon } from 'lucide-react'
import { SidebarAccount } from '@brokoli/auth'
import { AppShell, Brand, BrandIcon, IconButton, Menu, NavSection, cx, type BrandIconName, type MenuItem } from '@brokoli/ui'
import type { ShellAction, ShellPage } from './commands'
import { openOverlay } from './overlay'
import { itemActive, type Section } from './sections'
import { SectionTabs } from './SectionTabs'
import { ShellOverlays, SidebarSearch, SidebarStatus } from './Sidebar'
import { useFolded } from './useFolded'
import './shell.css'

export type Place = {
  to: string
  label: string
  icon: LucideIcon | BrandIconName
  /** The addresses it stands for, each with what is under it. */
  match: string[]
  /** How many things there wait for this person. */
  count?: number
}
export type PlaceGroup = { label?: string; items: Place[] }

/** The canvas of the pipeline editor needs the width. */
const needsWidth = (pathname: string) => /^\/pipelines\/[^/]+\/edit$/.test(pathname)

/**
 * What is around every page: the side menu with its places, the tabs of the
 * pages that share a place, search and the shortcuts. An application says
 * which places it has. On a phone the menu is a bar with a row of places, and
 * everything in it stays within reach.
 */
export function AppFrame({
  edition,
  places,
  bottom = [],
  help,
  sections,
  pages,
  actions,
  top,
  incidents,
  userId,
  profileHref,
  avatarSrc,
  children,
}: {
  edition: 'Community' | 'Enterprise'
  places: PlaceGroup[]
  /** Places at the foot of the menu, next to Help. */
  bottom?: Place[]
  help: MenuItem[]
  sections: Section[]
  pages: ShellPage[]
  actions?: ShellAction[]
  /** Above the places, for example where a person is. It gets whether there is room for an icon only. */
  top?: (small: boolean) => ReactNode
  incidents?: boolean
  userId?: string
  profileHref?: string
  avatarSrc?: string | null
  children: ReactNode
}) {
  const { pathname } = useLocation()
  const { folded, phone, canToggle, toggle } = useFolded(needsWidth(pathname))
  const item = (place: Place) => <PlaceLink key={place.to} place={place} folded={folded} pathname={pathname} />
  const groups = places
    .filter((g) => g.items.length)
    .map((g, i) => (
      <NavSection key={g.label ?? i} label={folded || phone ? undefined : g.label}>
        {g.items.map(item)}
      </NavSection>
    ))
  const foot = (
    <div className="sh-frame-foot">
      {bottom.map(item)}
      <Menu
        label="Help"
        align="start"
        items={help}
        trigger={(props) => (
          <button type="button" {...props} className="bk-nav-item" title={folded ? 'Help' : undefined}>
            <CircleHelp size={18} aria-hidden="true" />
            {!folded && <span className="sh-place-label">Help</span>}
          </button>
        )}
      />
    </div>
  )
  const status = <SidebarStatus collapsed={folded || phone} incidents={incidents} currentUserId={userId} />
  const account = <SidebarAccount collapsed={folded || phone} profileHref={profileHref} avatarSrc={avatarSrc} />
  return (
    <AppShell
      collapsed={folded}
      sidebar={
        phone ? (
          <>
            <div className="sh-frame-bar">
              <Brand />
              <IconButton size="sm" label="Search" onClick={() => openOverlay('search')}>
                <Search size={16} aria-hidden="true" />
              </IconButton>
              {status}
              {top?.(true)}
              {account}
            </div>
            <div className="sh-frame-row">
              {groups}
              {foot}
            </div>
          </>
        ) : (
          <>
            <div className="sh-frame-head">
              <Brand edition={folded ? undefined : edition} compact={folded} />
              {canToggle && (
                <IconButton size="sm" label={folded ? 'Expand sidebar' : 'Collapse sidebar'} onClick={toggle}>
                  {folded ? <PanelLeftOpen size={16} aria-hidden="true" /> : <PanelLeftClose size={16} aria-hidden="true" />}
                </IconButton>
              )}
            </div>
            {top?.(folded)}
            <div className="sh-frame-places">
              <SidebarSearch collapsed={folded} />
              {groups}
            </div>
            {foot}
            {status}
            {account}
          </>
        )
      }
    >
      <SectionTabs sections={sections} pathname={pathname} />
      {children}
      <ShellOverlays pages={pages} actions={actions} />
    </AppShell>
  )
}

function PlaceLink({ place, folded, pathname }: { place: Place; folded: boolean; pathname: string }) {
  const { icon: Icon, label, count = 0 } = place
  const active = itemActive(place.match, pathname)
  return (
    <NavLink
      to={place.to}
      title={folded ? (count ? `${label}, ${count} need you` : label) : undefined}
      aria-current={active ? 'page' : undefined}
      className={() => cx('bk-nav-item', active && 'active')}
    >
      {typeof Icon === 'string' ? <BrandIcon name={Icon} size={18} /> : <Icon size={18} aria-hidden="true" />}
      {!folded && <span className="sh-place-label">{label}</span>}
      {count > 0 &&
        (folded ? (
          <span className="sh-place-dot" aria-hidden="true" />
        ) : (
          <span className="sh-place-count" aria-label={`${count} need you`}>
            {count > 99 ? '99+' : count}
          </span>
        ))}
    </NavLink>
  )
}
