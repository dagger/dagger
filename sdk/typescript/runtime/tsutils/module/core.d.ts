export const gitHTTPAuth: unknown
export const registryAuth: unknown
export const socket: unknown

export type ConnectOpts = {
  Workdir?: string
  LogOutput?: unknown
}

export type CallbackFct = (client: unknown) => Promise<void>

export function connection(
  cb: () => Promise<void>,
  opts?: ConnectOpts,
): Promise<void>
export function connect(cb: CallbackFct, opts?: ConnectOpts): Promise<void>
export class Context {}
export class BaseClient {}

export type ArgumentOptions = {
  defaultPath?: string
  ignore?: string[]
  batch?: boolean
}

export function func(alias?: string): MethodDecorator
export function check(): MethodDecorator
export function generate(): MethodDecorator
export function up(): MethodDecorator
export function agent(): MethodDecorator
export function argument(opts?: ArgumentOptions): ParameterDecorator
export function object(): ClassDecorator
export function collection(): ClassDecorator
export function keys(): PropertyDecorator
export function get(): MethodDecorator
export function delta(): PropertyDecorator
export function field(alias?: string): PropertyDecorator
export function enumType(): ClassDecorator
export function entrypoint(files: string[]): Promise<void>
export function getRegisteredClass(
  name: string,
): { new (...args: unknown[]): unknown } | undefined

export function getTracer(name?: string): unknown
