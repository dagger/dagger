// The listener and all its descendants share a single node(id:) argument.
// Start the allocation only when a query runs. A failed allocation can retry.
type Selection = { select(name: string): { execute<T>(): Promise<T> } }

const pending = new WeakMap<object, () => Promise<void>>()

export function listenerArgs(ctx: Selection) {
  const allocation = { _ctx: ctx }
  let resolved: string | undefined
  let loading: Promise<void> | undefined
  const args = {
    // The session package can also resolve this as a nested object argument.
    get id(): string | typeof allocation {
      return resolved ?? allocation
    },
    set id(value: string) {
      resolved ??= value
      pending.delete(args)
    },
  }
  pending.set(args, () => {
    loading ??= ctx
      .select("id")
      .execute<string>()
      .then(
        (id) => {
          args.id = id
        },
        (err) => {
          loading = undefined
          throw err
        },
      )
    return loading
  })
  return args
}

export function resolveListener(args: object) {
  return pending.get(args)?.()
}
