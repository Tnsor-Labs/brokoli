/**
 * The short name of a run, or of another thing with an id of its own. It is
 * the end of the id: ids begin with the time, so the beginning is the same
 * for everything made within about a minute.
 */
export const shortId = (id: string) => id.slice(-8)
