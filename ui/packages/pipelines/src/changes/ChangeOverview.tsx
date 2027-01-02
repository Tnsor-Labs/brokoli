import ReactMarkdown from 'react-markdown'
import { Bot, User } from 'lucide-react'
import { type ChangeRequest } from '@brokoli/api'
import { Callout, cx, formatDateTime, formatRelative } from '@brokoli/ui'
import { changeAuthor } from '../runs/changes'
import { diffCounts } from './review'

/** What a change request says, and where it came from. */
export function Overview({ cr }: { cr: ChangeRequest }) {
  const agent = cr.created_by_kind === 'agent'
  const Icon = agent ? Bot : User
  return (
    <div className="bk-cr-overview">
      <div className="bk-cr-main">
        {!cr.validation.valid && (
          <Callout tone="danger" title="The proposed pipeline is not valid">
            <ul>
              {(cr.validation.errors ?? []).map((e, i) => (
                <li key={i}>{e}</li>
              ))}
            </ul>
          </Callout>
        )}
        {cr.stale && (
          <Callout tone="warning" title="The pipeline changed since this was proposed">
            Applying it would undo those changes. Decline it and ask for a new proposal based on the
            current version.
          </Callout>
        )}
        {cr.reason && (
          <Callout
            tone="info"
            title={`${cr.status === 'applied' ? 'Applied' : 'Declined'} by ${cr.decided_by_name ?? 'someone'}`}
          >
            {cr.reason}
          </Callout>
        )}
        <article className="bk-cr-doc" aria-label="Description">
          <header className="bk-cr-doc-head">
            <span className={cx('bk-cr-avatar', agent && 'is-agent')} aria-hidden="true">
              <Icon size={16} />
            </span>
            <span className="bk-cr-doc-who">
              <strong>{cr.created_by_name || 'someone'}</strong>
              {agent && <span className="bk-cr-tag">Agent</span>}
              {agent && cr.on_behalf_of && (
                <span className="bk-cr-doc-for">on behalf of {cr.on_behalf_of}</span>
              )}
            </span>
            <time
              className="bk-cr-doc-time"
              dateTime={cr.created_at}
              title={formatDateTime(cr.created_at)}
            >
              proposed {formatRelative(cr.created_at)}
            </time>
          </header>
          <div className="bk-cr-markdown">
            {cr.description ? (
              <ReactMarkdown>{cr.description}</ReactMarkdown>
            ) : (
              <p className="bk-muted">
                No description was given. The Changes and Test tabs show what it does.
              </p>
            )}
          </div>
        </article>
      </div>
      <Details cr={cr} />
    </div>
  )
}

function Details({ cr }: { cr: ChangeRequest }) {
  const c = diffCounts(cr.diff)
  const touched = [
    c.added && `${c.added} added`,
    c.changed && `${c.changed} changed`,
    c.removed && `${c.removed} removed`,
  ].filter(Boolean) as string[]
  return (
    <aside className="bk-cr-details" aria-label="Details">
      <dl>
        <div>
          <dt>Status</dt>
          <dd>
            {cr.status === 'open'
              ? cr.stale
                ? 'Open, out of date'
                : 'Open, awaiting a decision'
              : cr.status === 'applied'
                ? `Applied as version ${cr.applied_version ?? ''}`
                : 'Declined'}
          </dd>
        </div>
        <div>
          <dt>Proposed by</dt>
          <dd>{changeAuthor(cr)}</dd>
        </div>
        <div>
          <dt>Against</dt>
          <dd>version {cr.base_version}</dd>
        </div>
        <div>
          <dt>Validation</dt>
          <dd className={cr.validation.valid ? 'is-ok' : 'is-bad'}>
            {cr.validation.valid ? 'Passes' : `${(cr.validation.errors ?? []).length} error(s)`}
          </dd>
        </div>
        <div>
          <dt>Steps</dt>
          <dd>{touched.length ? touched.join(', ') : 'none'}</dd>
        </div>
        {c.edges > 0 && (
          <div>
            <dt>Connections</dt>
            <dd>{c.edges} rewired</dd>
          </div>
        )}
        {c.settings > 0 && (
          <div>
            <dt>Settings</dt>
            <dd>{(cr.diff?.pipeline ?? []).map((f) => f.field).join(', ')}</dd>
          </div>
        )}
        {cr.delivery?.url && (
          <div>
            <dt>Pull request</dt>
            <dd>
              <a href={cr.delivery.url} target="_blank" rel="noreferrer">
                {cr.delivery.ref || 'Open'}
              </a>
            </dd>
          </div>
        )}
      </dl>
      <p className="bk-cr-details-note">
        Nothing changes until someone who may edit this pipeline applies it. Applying is a save: the
        previous version stays in the history.
      </p>
    </aside>
  )
}
