import { useId, type ReactNode } from 'react'

/** A part of the form, with what it is about beside its fields. */
export function FormSection({ title, about, children }: { title: string; about?: ReactNode; children: ReactNode }) {
  const id = useId()
  return (
    <section className="ws-form-section" aria-labelledby={id}>
      <div>
        <h3 id={id}>{title}</h3>
        {about && <p>{about}</p>}
      </div>
      <div className="ws-form-section-fields">{children}</div>
    </section>
  )
}
