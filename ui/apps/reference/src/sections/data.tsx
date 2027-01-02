import { useState } from 'react'
import { Kbd, Pagination, RowsTable, RunBars, StatusBadge } from '@brokoli/ui'
import type { Section } from '../reference'

export const data: Section = {
  title: 'Data',
  file: 'apps/reference/src/sections/data.tsx',
  entries: [
    {
      of: [],
      use: 'A list of things someone opens is a table with the class bk-table. Numbers stand on the right in cells with is-num, so they can be compared.',
      states: {
        Table: () => (
          <table className="bk-table">
            <thead>
              <tr>
                <th>Pipeline</th>
                <th>Last run</th>
                <th>Last runs</th>
                <th className="is-num">Rows</th>
              </tr>
            </thead>
            <tbody>
              {[
                [
                  'Daily orders',
                  'success',
                  '12,480',
                  ['success', 'success', 'failed', 'success', 'success'],
                ] as const,
                ['Customer export', 'running', '310', ['success', 'running']] as const,
              ].map(([name, status, rows, runs]) => (
                <tr key={name}>
                  <td>{name}</td>
                  <td>
                    <StatusBadge status={status} />
                  </td>
                  <td>
                    <RunBars statuses={[...runs]} />
                  </td>
                  <td className="is-num">{rows}</td>
                </tr>
              ))}
            </tbody>
          </table>
        ),
      },
    },
    {
      of: ['RowsTable'],
      use: 'Rows of data as they are: a preview, a sample, the result of a query. It keeps an empty value apart from an empty text.',
      states: {
        Rows: () => (
          <RowsTable
            columns={['id', 'name', 'country']}
            rows={[
              { id: 1, name: 'Ana', country: 'MZ' },
              { id: 2, name: '', country: null },
            ]}
          />
        ),
      },
    },
    {
      of: ['RunBars'],
      use: 'How the last runs went, oldest first. Places without a run stay open, so rows of a table line up.',
      states: {
        'A few runs': () => <RunBars statuses={['success', 'failed', 'success']} slots={12} />,
        None: () => <RunBars statuses={[]} slots={12} />,
      },
    },
    {
      of: ['Pagination'],
      use: 'For lists the server sends in parts. It is not there when everything fits on one page.',
      states: {
        Pages: function Pages() {
          const [page, setPage] = useState(1)
          return <Pagination page={page} pageSize={25} total={212} onPage={setPage} label="runs" />
        },
      },
    },
    {
      of: ['Kbd'],
      use: 'A key, next to the action it does.',
      states: {
        Key: () => (
          <>
            Save <Kbd>Ctrl S</Kbd>
          </>
        ),
      },
    },
  ],
}
