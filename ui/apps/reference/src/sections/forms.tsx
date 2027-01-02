import { useState } from 'react'
import {
  Checkbox,
  Field,
  Input,
  Kbd,
  RadioCards,
  ScheduleEcho,
  SearchInput,
  SegmentedControl,
  Select,
  Switch,
  Textarea,
} from '@brokoli/ui'
import type { Section } from '../reference'

export const forms: Section = {
  title: 'Forms',
  file: 'apps/reference/src/sections/forms.tsx',
  entries: [
    {
      of: ['Field', 'Input', 'Select', 'Textarea'],
      use: 'A control always stands in a Field, which ties the label, the hint and the error to it. The hint says what a good value looks like; the error says what to change.',
      states: {
        'With a hint': () => (
          <Field label="Connection id" hint="Steps refer to it. Letters, numbers and dashes.">
            <Input mono placeholder="shop-db" />
          </Field>
        ),
        'With an error': () => (
          <Field label="Port" error="A port is a number between 1 and 65535." required>
            <Input mono invalid defaultValue="54x2" />
          </Field>
        ),
        Select: () => (
          <Field label="When the source has a new column">
            <Select defaultValue="add">
              <option value="add">Add it to the destination</option>
              <option value="ignore">Leave it out</option>
              <option value="fail">Stop the run</option>
            </Select>
          </Field>
        ),
        'More than one line': () => (
          <Field label="Query">
            <Textarea mono rows={3} defaultValue={'SELECT *\nFROM public.orders'} />
          </Field>
        ),
        Disabled: () => (
          <Field label="Type" hint="It cannot be changed after the connection is made.">
            <Input disabled defaultValue="PostgreSQL" />
          </Field>
        ),
      },
    },
    {
      of: ['SearchInput'],
      use: 'Filters what is on the page while someone types. Escape clears it. Its placeholder names what it searches.',
      states: {
        Empty: function Empty() {
          const [q, setQ] = useState('')
          return (
            <SearchInput
              value={q}
              onChange={setQ}
              placeholder="Search by name or tag"
              shortcut={<Kbd>/</Kbd>}
            />
          )
        },
        Filled: function Filled() {
          const [q, setQ] = useState('orders')
          return <SearchInput value={q} onChange={setQ} placeholder="Search by name or tag" />
        },
      },
    },
    {
      of: ['RadioCards'],
      use: 'One choice of a few that each need a sentence. When a choice is not possible here, the card says why in place of its text. For choices of one word use SegmentedControl, for many use Select.',
      states: {
        Choice: function Choice() {
          const [mode, setMode] = useState('full')
          return (
            <RadioCards
              label="How the copies stay current"
              value={mode}
              onChange={setMode}
              options={[
                {
                  value: 'full',
                  title: 'Full refresh',
                  text: 'Copies every row again on each run.',
                },
                {
                  value: 'inc',
                  title: 'Incremental',
                  text: 'Copies the rows that are new since the last run.',
                },
                {
                  value: 'log',
                  title: 'Change log',
                  blocked: 'The source keeps no change log that can be read.',
                },
              ]}
            />
          )
        },
      },
    },
    {
      of: ['SegmentedControl'],
      use: 'Switches between a few views of the same thing, or filters a list. Counts tell what is behind each before it is opened.',
      states: {
        'With counts': function WithCounts() {
          const [v, setV] = useState('all')
          return (
            <SegmentedControl
              label="Which pipelines"
              value={v}
              onChange={setV}
              options={[
                { value: 'all', label: 'All', count: 24 },
                { value: 'failing', label: 'Needs attention', count: 2 },
                { value: 'paused', label: 'Paused', count: 0 },
              ]}
            />
          )
        },
        Small: function Small() {
          const [v, setV] = useState('table')
          return (
            <SegmentedControl
              size="sm"
              label="Show as"
              value={v}
              onChange={setV}
              options={[
                { value: 'table', label: 'Table' },
                { value: 'json', label: 'JSON' },
              ]}
            />
          )
        },
      },
    },
    {
      of: ['Checkbox', 'Switch'],
      use: 'A checkbox is part of a form and counts when the form is saved. A switch acts at once, so it never stands in a form with a Save button.',
      states: {
        Checkbox: () => (
          <Checkbox
            label="Create the table if it is not there"
            description="With the columns of the source."
            defaultChecked
          />
        ),
        'Checkbox, disabled': () => (
          <Checkbox
            label="Keep deleted rows"
            description="Only a full refresh sees deletions."
            disabled
          />
        ),
        Switch: function On() {
          const [on, setOn] = useState(true)
          return (
            <>
              <Switch checked={on} onChange={setOn} label="Run on schedule" />{' '}
              <span>{on ? 'Runs on schedule' : 'Paused'}</span>
            </>
          )
        },
      },
    },
    {
      of: ['ScheduleEcho'],
      use: 'Stands below the field in which someone writes a schedule, and says how the server understood it, with the next times.',
      states: {
        Understood: () => (
          <ScheduleEcho
            said={{
              valid: true,
              cron: '0 9 * * 1-5',
              description: 'Every weekday at 9:00',
              timezone: 'Africa/Maputo',
              next: ['2027-01-04T07:00:00Z', '2027-01-05T07:00:00Z'],
            }}
          />
        ),
        'Not understood': () => (
          <ScheduleEcho
            said={{
              valid: false,
              error: '"every wekday" is not a time this reads.',
              suggestion: 'every weekday at 9am',
            }}
            onSuggestion={() => {}}
          />
        ),
        'Being asked': () => <ScheduleEcho said={null} />,
      },
    },
  ],
}
