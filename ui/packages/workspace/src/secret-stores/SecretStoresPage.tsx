import { useState } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { FlaskConical, KeyRound, PencilLine, Plus, Trash2 } from 'lucide-react'
import { secretStoreApi, type SecretStore } from '@brokoli/api'
import { useSession } from '@brokoli/auth'
import {
  Badge,
  Button,
  Callout,
  ConfirmDialog,
  EmptyState,
  IconButton,
  LoadError,
  LoadingTable,
  Page,
  PageHeader,
  formatRelative,
  useToast,
} from '@brokoli/ui'
import { storesUnavailable } from './useSecretStores'
import { METHOD_LABEL } from './providers'
import { StoreForm } from './StoreForm'
import { TestStore } from './TestStore'
import '../workspace.css'

/** A workspace's secret stores (ADR-041): where connections can read their credentials from. */
export function SecretStoresPage() {
  const session = useSession()
  const toast = useToast()
  const queryClient = useQueryClient()
  const list = useQuery({
    queryKey: ['secret-stores'],
    queryFn: secretStoreApi.list,
    retry: (n, e) => !storesUnavailable(e) && n < 2,
  })
  const providers = useQuery({
    queryKey: ['secret-stores', 'providers'],
    queryFn: secretStoreApi.providers,
  })
  const [editing, setEditing] = useState<SecretStore | 'new' | null>(null)
  const [testing, setTesting] = useState<SecretStore | null>(null)
  const [deleting, setDeleting] = useState<SecretStore | null>(null)
  const all = list.data ?? []
  const providerList = providers.data ?? []
  const canCreate = session.can('connections.create') && providerList.length > 0
  const canEdit = session.can('connections.edit')

  const header = (
    <PageHeader
      title="Secret stores"
      description="Your own secret managers. A connection's credential can be a reference into one, read where the node runs and never stored in Brokoli."
      actions={
        canCreate && (
          <Button
            variant="primary"
            icon={<Plus size={16} aria-hidden="true" />}
            onClick={() => setEditing('new')}
          >
            New secret store
          </Button>
        )
      }
    />
  )

  if (list.isError && storesUnavailable(list.error))
    return (
      <Page>
        {header}
        <Callout tone="info" title="Not available on this server">
          This server's metadata store does not support secret stores. Connections can still use
          stored credentials and the operator's references.
        </Callout>
      </Page>
    )

  return (
    <Page>
      {header}
      {list.isError ? (
        <LoadError what="Secret stores" error={list.error} onRetry={list.refetch} />
      ) : list.isPending ? (
        <LoadingTable label="Loading secret stores" columns={[2, 1, 2, 1]} rows={3} />
      ) : !all.length ? (
        <div className="ws-empty">
          <EmptyState
            icon={<KeyRound size={20} aria-hidden="true" />}
            title="No secret stores yet"
            action={
              canCreate && (
                <Button
                  variant="primary"
                  icon={<Plus size={16} aria-hidden="true" />}
                  onClick={() => setEditing('new')}
                >
                  Add a secret store
                </Button>
              )
            }
          >
            {providerList.length
              ? 'Connect a secret manager such as Vault or AWS Secrets Manager, then point connection credentials at it.'
              : 'This server offers no secret-manager providers yet.'}
          </EmptyState>
        </div>
      ) : (
        <div className="bk-table-wrap">
          <table className="bk-table is-stacking ws-table">
            <thead>
              <tr>
                <th scope="col">Store</th>
                <th scope="col">Provider</th>
                <th scope="col">Authentication</th>
                <th scope="col">Updated</th>
                <th scope="col">
                  <span className="bk-sr-only">Actions</span>
                </th>
              </tr>
            </thead>
            <tbody>
              {all.map((s) => (
                <tr
                  key={s.id}
                  className={canEdit ? 'is-clickable' : undefined}
                  onClick={() => canEdit && setEditing(s)}
                >
                  <td>
                    <div className="ws-name">
                      <span className="ws-type-icon is-secret">
                        <KeyRound size={16} aria-hidden="true" />
                      </span>
                      <span>
                        <code>{s.name}</code>
                        <small>{s.description || `secret://${s.name}/...`}</small>
                      </span>
                    </div>
                  </td>
                  <td>
                    <code>{s.provider}</code>
                  </td>
                  <td>
                    <Badge tone={s.auth_method === 'token' ? 'warning' : 'neutral'}>
                      {METHOD_LABEL[s.auth_method] ?? s.auth_method}
                    </Badge>
                  </td>
                  <td data-label="Updated">{formatRelative(s.updated_at)}</td>
                  <td className="is-actions">
                    <div className="ws-actions" onClick={(e) => e.stopPropagation()}>
                      {session.can('connections.test') && (
                        <IconButton
                          size="sm"
                          label={`Test ${s.name}`}
                          onClick={() => setTesting(s)}
                        >
                          <FlaskConical size={15} aria-hidden="true" />
                        </IconButton>
                      )}
                      {canEdit && (
                        <IconButton
                          size="sm"
                          label={`Edit ${s.name}`}
                          onClick={() => setEditing(s)}
                        >
                          <PencilLine size={15} aria-hidden="true" />
                        </IconButton>
                      )}
                      {session.can('connections.delete') && (
                        <IconButton
                          size="sm"
                          variant="danger"
                          label={`Delete ${s.name}`}
                          onClick={() => setDeleting(s)}
                        >
                          <Trash2 size={15} aria-hidden="true" />
                        </IconButton>
                      )}
                    </div>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {editing && providerList.length > 0 && (
        <StoreForm
          existing={editing === 'new' ? undefined : editing}
          providers={providerList}
          onClose={() => setEditing(null)}
        />
      )}
      {testing && <TestStore store={testing} onClose={() => setTesting(null)} />}
      {deleting && (
        <ConfirmDialog
          title={`Delete ${deleting.name}?`}
          tone="danger"
          confirmLabel="Delete store"
          onCancel={() => setDeleting(null)}
          onConfirm={async () => {
            await secretStoreApi.remove(deleting.id)
            await queryClient.invalidateQueries({ queryKey: ['secret-stores'] })
            toast.success(`Deleted ${deleting.name}`)
            setDeleting(null)
          }}
        >
          <p>
            A store a connection refers to cannot be deleted; the server names those connections so
            you can change them first.
          </p>
        </ConfirmDialog>
      )}
    </Page>
  )
}
