import { useState } from 'react'
import type { ConnectionTypeMeta } from '@brokoli/api'
import { Badge, Callout, Modal, SearchInput } from '@brokoli/ui'
import { CATEGORY_LABEL, USABLE_BY_NODES, groupTypes } from './catalog'
import { VendorIcon } from './VendorIcon'

/** The first step of a new connection: which system it is. */
export function TypeCatalog({ types, onPick, onClose }: { types: ConnectionTypeMeta[]; onPick: (type: string) => void; onClose: () => void }) {
  const [query, setQuery] = useState('')
  const q = query.trim().toLowerCase()
  const found = types.filter((t) => !q || `${t.label} ${t.type} ${t.description ?? ''}`.toLowerCase().includes(q))
  return (
    <Modal title="New connection" description="Which system do you want to connect to?" size="lg" className="ws-connection" onClose={onClose}>
      <div className="ws-catalog">
        <SearchInput value={query} onChange={setQuery} placeholder="Search, for example postgres, bucket or api" autoFocus />
        {!types.length && <Callout tone="warning">The server returned no connection types.</Callout>}
        {groupTypes(found).map((g) => (
          <section key={g.category}>
            <h3>{CATEGORY_LABEL[g.category]}</h3>
            <div className="ws-catalog-grid">
              {g.types.map((t) => (
                <button key={t.type} type="button" className="ws-type-card" onClick={() => onPick(t.type)}>
                  <span className="ws-type-icon is-brand">
                    <VendorIcon type={t.type} category={t.category} size={18} />
                  </span>
                  <span>
                    <strong>{t.label}</strong>
                    <small>{t.description}</small>
                    {!USABLE_BY_NODES.has(t.type) && <Badge tone="warning">Steps cannot use it yet</Badge>}
                  </span>
                </button>
              ))}
            </div>
          </section>
        ))}
        {types.length > 0 && !found.length && <p className="ws-muted">No system matches "{query}". Generic stores the settings of any other one.</p>}
      </div>
    </Modal>
  )
}
