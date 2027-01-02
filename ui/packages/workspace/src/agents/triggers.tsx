import { useQuery } from '@tanstack/react-query'
import { pipelineApi } from '@brokoli/api'
import { ShownOnce } from '@brokoli/ui'

export const triggersKey = (agentId: string) => ['agents', agentId, 'triggers'] as const

export function usePipelineNames() {
  const q = useQuery({
    queryKey: ['agents', 'pipelines'],
    queryFn: pipelineApi.list,
    staleTime: 60_000,
  })
  const names = new Map((q.data ?? []).map((p) => [p.id, p.name]))
  return { pipelines: q.data ?? [], name: (id: string) => names.get(id) ?? id }
}

export function SecretOnce({ secret, onDismiss }: { secret: string; onDismiss: () => void }) {
  return (
    <ShownOnce values={[{ label: 'The signing secret', text: secret }]} onSaved={onDismiss}>
      This is the only time it is shown. The receiver verifies each delivery with it (Standard Webhooks).
    </ShownOnce>
  )
}
