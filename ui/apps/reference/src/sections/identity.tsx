import { AGENT_AVATARS, AgentAvatar, Avatar, Brand, BrandIcon } from '@brokoli/ui'
import type { Section } from '../reference'

export const identity: Section = {
  title: 'Identity',
  file: 'apps/reference/src/sections/identity.tsx',
  entries: [
    {
      of: ['Brand', 'BrandIcon'],
      use: 'The mark of the product, and the pictures of its step types. Everything else uses Lucide icons, so pictures of one weight stand next to each other.',
      states: {
        Brand: () => (
          <>
            <Brand /> <Brand edition="Community" /> <Brand compact />
          </>
        ),
        'Step types': () => (
          <>
            <BrandIcon name="bk-node-database-source" /> <BrandIcon name="bk-node-transform" />{' '}
            <BrandIcon name="bk-node-quality-check" /> <BrandIcon name="bk-node-database-sink" />
          </>
        ),
      },
    },
    {
      of: ['Avatar', 'AgentAvatar'],
      use: 'A person has a photo or initials, an agent has a face of its own, so nobody takes one for the other.',
      states: {
        People: () => (
          <>
            <Avatar name="Ada Lovelace" size="sm" /> <Avatar name="Ada Lovelace" />{' '}
            <Avatar name="Ada Lovelace" size="lg" />
          </>
        ),
        Agents: () =>
          AGENT_AVATARS.map((a) => (
            <AgentAvatar key={a.name} avatar={a.name} size={36} label={a.label} />
          )),
      },
    },
  ],
}
