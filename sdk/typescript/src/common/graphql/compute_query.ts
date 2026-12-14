/* eslint-disable @typescript-eslint/no-explicit-any */
import { ClientError, gql, GraphQLClient } from "graphql-request"

import { resolveListener } from "../../../packages/core/listener.js"
import {
  GraphQLRequestError,
  TooManyNestedObjectsError,
  UnknownDaggerError,
  NotAwaitedRequestError,
  ExecError,
} from "../errors/index.js"

export type QueryTree = {
  operation: string
  args?: Record<string, unknown>
  // When set, children are wrapped in an inline fragment:
  // operation(args) { ... on inlineType { children } }
  inlineType?: string
}

export type Metadata = {
  [key: string]: {
    is_enum?: boolean
    value_to_name?: (value: any) => string
  }
}

/**
 * Format argument into GraphQL query format.
 */
function buildArgs(args: any): string {
  const metadata: Metadata = args.__metadata || {}

  // Remove unwanted quotes
  const formatValue = (key: string, value: string) => {
    // Special treatment for enumeration, they must be inserted without quotes
    if (metadata[key]?.is_enum) {
      return JSON.stringify(metadata[key].value_to_name?.(value)).replace(
        /['"]+/g,
        "",
      )
    }

    return JSON.stringify(value).replace(
      /\{"[a-zA-Z]+":|,"[a-zA-Z]+":/gi,
      (str) => {
        return str.replace(/"/g, "")
      },
    )
  }

  if (args === undefined || args === null) {
    return ""
  }

  const formattedArgs = Object.entries(args).reduce(
    (acc: any, [key, value]) => {
      // Ignore internal metadata key
      if (key === "__metadata") {
        return acc
      }

      if (value !== undefined && value !== null) {
        acc.push(`${key}: ${formatValue(key, value as string)}`)
      }

      return acc
    },
    [],
  )

  if (formattedArgs.length === 0) {
    return ""
  }

  return `(${formattedArgs})`
}

/**
 * Find QueryTree, convert them into GraphQl query
 * then compute and return the result to the appropriate field
 */
async function computeNestedQuery(
  query: QueryTree[],
  client: GraphQLClient,
): Promise<void> {
  // Check if there is a nested queryTree to be executed
  const isQueryTree = (value: any) => value["_ctx"] !== undefined

  // Prepare query tree for final query by computing nested queries
  // and building it with their results.
  const computeQueryTree = async (value: any): Promise<string> => {
    // Resolve sub queries if operation's args is a subquery
    for (const op of value["_ctx"]["_queryTree"]) {
      await computeNestedQuery([op], client)
    }

    // push an id that will be used by the container
    return buildQuery([
      ...value["_ctx"]["_queryTree"],
      {
        operation: "id",
      },
    ])
  }

  const resolveValue = async (value: any): Promise<any> => {
    if (value === null || typeof value !== "object") {
      return value
    }
    if (isQueryTree(value)) {
      return await compute(await computeQueryTree(value), client)
    }
    if (Array.isArray(value)) {
      return await Promise.all(value.map(resolveValue))
    }
    // Input objects are plain records. Do not traverse scalar instances (e.g.
    // Date), whose own serialization must be preserved.
    const prototype = Object.getPrototypeOf(value)
    if (prototype === Object.prototype || prototype === null) {
      return Object.fromEntries(
        await Promise.all(
          Object.entries(value).map(async ([key, child]) => [
            key,
            await resolveValue(child),
          ]),
        ),
      )
    }
    return value
  }

  // Cache resolved arguments on the query, but copy nested input objects and
  // arrays so the caller's File-typed fields are not replaced with strings.
  for (const q of query) {
    if (q.args) {
      const pending = resolveListener(q.args)
      if (pending) await pending
      await Promise.all(
        Object.entries(q.args).map(async ([key, value]) => {
          if (key !== "__metadata") {
            q.args![key] = await resolveValue(value)
          }
        }),
      )
    }
  }
}

/**
 * Convert the queryTree into a GraphQL query
 * @param q
 * @returns
 */
export function buildQuery(q: QueryTree[]): string {
  const query = q.reduce((acc, { operation, args, inlineType }, i) => {
    const qLen = q.length
    const isLast = qLen - 1 === i

    acc += ` ${operation} ${args ? `${buildArgs(args)}` : ""}`

    if (!isLast) {
      acc += " {"
      if (inlineType) {
        acc += ` ... on ${inlineType} {`
      }
    } else {
      // Close inline fragments and braces
      let closes = ""
      for (let j = i - 1; j >= 0; j--) {
        if (q[j].inlineType) {
          closes += " }"
        }
        closes += " }"
      }
      acc += closes
    }

    return acc
  }, "")

  return `{${query} }`
}

/**
 * Convert querytree into a Graphql query then compute it
 * @param q | QueryTree[]
 * @param client | GraphQLClient
 * @returns
 */
export async function computeQuery<T>(
  q: QueryTree[],
  client: GraphQLClient,
): Promise<T> {
  await computeNestedQuery(q, client)

  const query = buildQuery(q)

  return await compute(query, client)
}

/**
 * Return a Graphql query result flattened
 * @param response any
 * @returns
 */
export function queryFlatten<T>(response: any): T {
  // Recursion break condition
  // If our response is not an object or an array we assume we reached the value
  if (!(response instanceof Object) || Array.isArray(response)) {
    return response
  }

  const keys = Object.keys(response)

  if (keys.length != 1) {
    // Dagger is currently expecting to only return one value
    // If the response is nested in a way were more than one object is nested inside throw an error
    throw new TooManyNestedObjectsError(
      "Too many nested objects inside graphql response",
      {
        response: response,
      },
    )
  }

  const nestedKey = keys[0]

  return queryFlatten(response[nestedKey])
}

/**
 * Send a GraphQL document to the server
 * return a flatten result
 * @hidden
 */
export async function compute<T>(
  query: string,
  client: GraphQLClient,
): Promise<T> {
  let computeQuery: Awaited<T>
  try {
    computeQuery = await client.request(gql`
      ${query}
    `)
  } catch (e: any) {
    if (e instanceof ClientError) {
      const msg = e.response.errors?.[0]?.message ?? `API Error`
      const ext = e.response.errors?.[0]?.extensions

      if (ext?._type === "EXEC_ERROR") {
        throw new ExecError(msg, {
          cmd: (ext.cmd as string[]) ?? [],
          exitCode: (ext.exitCode as number) ?? -1,
          stdout: (ext.stdout as string) ?? "",
          stderr: (ext.stderr as string) ?? "",
          extensions: ext,
        })
      }

      throw new GraphQLRequestError(msg, {
        error: e,
        cause: e,
      })
    }

    // Looking for connection error in case the function has not been awaited.
    if (e.errno === "ECONNREFUSED") {
      throw new NotAwaitedRequestError(
        "Encountered an error while requesting data via graphql through a synchronous call. Make sure the function called is awaited.",
        { cause: e },
      )
    }

    // Just throw the unknown error
    throw new UnknownDaggerError(
      "Encountered an unknown error while requesting data via graphql",
      {
        cause: e,
      },
    )
  }

  return queryFlatten(computeQuery)
}
