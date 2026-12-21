#![allow(clippy::needless_lifetimes)]

use crate::core::cli_session::DaggerSessionProc;
use crate::core::graphql_client::DynGraphQLClient;
use crate::errors::DaggerError;
use crate::id::IntoID;
use crate::loadable::Loadable;
use crate::querybuilder::Selection;
use derive_builder::Builder;
use serde::{Deserialize, Serialize};
use std::sync::Arc;

#[derive(Serialize, Deserialize, PartialEq, Debug, Clone)]
pub struct Bytes(pub String);
impl From<&str> for Bytes {
    fn from(value: &str) -> Self {
        Self(value.to_string())
    }
}
impl From<String> for Bytes {
    fn from(value: String) -> Self {
        Self(value)
    }
}
impl Bytes {
    fn quote(&self) -> String {
        format!("\"{}\"", self.0.clone())
    }
}
#[derive(Serialize, Deserialize, PartialEq, Debug, Clone)]
pub struct Id(pub String);
impl From<&str> for Id {
    fn from(value: &str) -> Self {
        Self(value.to_string())
    }
}
impl From<String> for Id {
    fn from(value: String) -> Self {
        Self(value)
    }
}
impl IntoID<Id> for Id {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { Ok::<Id, DaggerError>(self) })
    }
}
impl Id {
    fn quote(&self) -> String {
        format!("\"{}\"", self.0.clone())
    }
}
#[derive(Serialize, Deserialize, PartialEq, Debug, Clone)]
pub struct Json(pub String);
impl From<&str> for Json {
    fn from(value: &str) -> Self {
        Self(value.to_string())
    }
}
impl From<String> for Json {
    fn from(value: String) -> Self {
        Self(value)
    }
}
impl Json {
    fn quote(&self) -> String {
        format!("\"{}\"", self.0.clone())
    }
}
#[derive(Serialize, Deserialize, PartialEq, Debug, Clone)]
pub struct Platform(pub String);
impl From<&str> for Platform {
    fn from(value: &str) -> Self {
        Self(value.to_string())
    }
}
impl From<String> for Platform {
    fn from(value: String) -> Self {
        Self(value)
    }
}
impl Platform {
    fn quote(&self) -> String {
        format!("\"{}\"", self.0.clone())
    }
}
#[derive(Serialize, Deserialize, PartialEq, Debug, Clone)]
pub struct Void(pub String);
impl From<&str> for Void {
    fn from(value: &str) -> Self {
        Self(value.to_string())
    }
}
impl From<String> for Void {
    fn from(value: String) -> Self {
        Self(value)
    }
}
impl Void {
    fn quote(&self) -> String {
        format!("\"{}\"", self.0.clone())
    }
}
#[derive(Serialize, Deserialize, Debug, PartialEq, Clone)]
pub struct BuildArg {
    #[serde(rename = "name")]
    pub name: String,
    #[serde(rename = "value")]
    pub value: String,
}
#[derive(Serialize, Deserialize, Debug, PartialEq, Clone)]
pub struct LlmContentBlockInput {
    #[serde(rename = "arguments")]
    pub arguments: Json,
    #[serde(rename = "callId")]
    pub call_id: String,
    #[serde(rename = "content")]
    pub content: Vec<LlmContentBlockInput>,
    #[serde(rename = "data")]
    pub data: Bytes,
    #[serde(rename = "errored")]
    pub errored: bool,
    #[serde(rename = "file")]
    pub file: Id,
    #[serde(rename = "kind")]
    pub kind: LlmContentBlockKind,
    #[serde(rename = "mimeType")]
    pub mime_type: String,
    #[serde(rename = "signature")]
    pub signature: String,
    #[serde(rename = "text")]
    pub text: String,
    #[serde(rename = "toolName")]
    pub tool_name: String,
}
#[derive(Serialize, Deserialize, Debug, PartialEq, Clone)]
pub struct LlmMessageOriginInput {
    #[serde(rename = "agentName")]
    pub agent_name: String,
    #[serde(rename = "kind")]
    pub kind: LlmMessageOriginKind,
    #[serde(rename = "ref")]
    pub r#ref: String,
    #[serde(rename = "replyTo")]
    pub reply_to: String,
}
#[derive(Serialize, Deserialize, Debug, PartialEq, Clone)]
pub struct PipelineLabel {
    #[serde(rename = "name")]
    pub name: String,
    #[serde(rename = "value")]
    pub value: String,
}
#[derive(Serialize, Deserialize, Debug, PartialEq, Clone)]
pub struct PortForward {
    #[serde(rename = "backend")]
    pub backend: isize,
    #[serde(rename = "frontend")]
    pub frontend: isize,
    #[serde(rename = "protocol")]
    pub protocol: NetworkProtocol,
}
/// An object that can be exported to the host.
/// Calling export writes the object to a path on the host filesystem and returns the path that was written.
pub trait Exportable {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send;
    fn export(
        &self,
        path: impl Into<String>,
    ) -> impl core::future::Future<Output = Result<String, DaggerError>> + Send;
}
#[derive(Clone)]
pub struct ExportableClient {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for ExportableClient {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl ExportableClient {
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    pub async fn export(&self, path: impl Into<String>) -> Result<String, DaggerError> {
        let mut query = self.selection.select("export");
        query = query.arg("path", path.into());
        query.execute(self.graphql_client.clone()).await
    }
}
impl Loadable for ExportableClient {
    fn graphql_type() -> &'static str {
        "Exportable"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Exportable for ExportableClient {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
    fn export(
        &self,
        path: impl Into<String>,
    ) -> impl core::future::Future<Output = Result<String, DaggerError>> + Send {
        let mut query = self.selection.select("export");
        query = query.arg("path", path.into());
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
/// An object with a globally unique ID.
pub trait Node {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send;
}
#[derive(Clone)]
pub struct NodeClient {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for NodeClient {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl NodeClient {
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Loadable for NodeClient {
    fn graphql_type() -> &'static str {
        "Node"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Node for NodeClient {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
/// An object whose serve function accepts connections for the lifetime of a socket.
pub trait SocketServer {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send;
    /// Serve connections until the engine stops the server.
    fn serve(
        &self,
        listener: impl IntoID<Id>,
    ) -> impl core::future::Future<Output = Result<Void, DaggerError>> + Send;
    /// Return a socket that starts this object's serve function on demand.
    fn as_socket(&self) -> Socket;
}
#[derive(Clone)]
pub struct SocketServerClient {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for SocketServerClient {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl SocketServerClient {
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Serve connections until the engine stops the server.
    pub async fn serve(&self, listener: impl IntoID<Id>) -> Result<Void, DaggerError> {
        let mut query = self.selection.select("serve");
        query = query.arg_lazy(
            "listener",
            Box::new(move || {
                let listener = listener.clone();
                Box::pin(async move { listener.into_id().await.unwrap().quote() })
            }),
        );
        query.execute(self.graphql_client.clone()).await
    }
    /// Return a socket that starts this object's serve function on demand.
    pub fn as_socket(&self) -> Socket {
        let query = self.selection.select("asSocket");
        Socket {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Loadable for SocketServerClient {
    fn graphql_type() -> &'static str {
        "SocketServer"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl SocketServer for SocketServerClient {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
    fn serve(
        &self,
        listener: impl IntoID<Id>,
    ) -> impl core::future::Future<Output = Result<Void, DaggerError>> + Send {
        let mut query = self.selection.select("serve");
        query = query.arg_lazy(
            "listener",
            Box::new(move || {
                let listener = listener.clone();
                Box::pin(async move { listener.into_id().await.unwrap().quote() })
            }),
        );
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
    fn as_socket(&self) -> Socket {
        let query = self.selection.select("asSocket");
        Socket {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
/// An object that can be force-evaluated.
/// Calling sync ensures that the object's entire dependency DAG has been evaluated, returning the object's ID once complete.
pub trait Syncer {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send;
    fn sync(&self) -> impl core::future::Future<Output = Result<Self, DaggerError>> + Send
    where
        Self: Sized;
}
#[derive(Clone)]
pub struct SyncerClient {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for SyncerClient {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl SyncerClient {
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    pub async fn sync(&self) -> Result<SyncerClient, DaggerError> {
        let query = self.selection.select("sync");
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(SyncerClient {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Syncer"),
            graphql_client: self.graphql_client.clone(),
        })
    }
}
impl Loadable for SyncerClient {
    fn graphql_type() -> &'static str {
        "Syncer"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Syncer for SyncerClient {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
    fn sync(&self) -> impl core::future::Future<Output = Result<Self, DaggerError>> + Send {
        let query = self.selection.select("sync");
        let proc = self.proc.clone();
        let graphql_client = self.graphql_client.clone();
        async move {
            let id: Id = query.execute(graphql_client.clone()).await?;
            Ok(Self {
                proc,
                selection: query
                    .root()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("Syncer"),
                graphql_client,
            })
        }
    }
}
#[derive(Clone)]
pub struct Address {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct AddressContainerOpts {
    /// Resolve the address's image tag live, ignoring the workspace lockfile: neither read a pinned value nor record one.
    /// A DAG address is unaffected: its module evaluates as usual.
    #[builder(setter(into, strip_option), default)]
    pub no_lock: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct AddressDirectoryOpts<'a> {
    #[builder(setter(into, strip_option), default)]
    pub exclude: Option<Vec<&'a str>>,
    #[builder(setter(into, strip_option), default)]
    pub gitignore: Option<bool>,
    #[builder(setter(into, strip_option), default)]
    pub include: Option<Vec<&'a str>>,
    #[builder(setter(into, strip_option), default)]
    pub no_cache: Option<bool>,
    /// Resolve the address's git ref live, ignoring the workspace lockfile: neither read a pinned value nor record one.
    /// A DAG address is unaffected: its module evaluates as usual.
    #[builder(setter(into, strip_option), default)]
    pub no_lock: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct AddressFileOpts<'a> {
    #[builder(setter(into, strip_option), default)]
    pub exclude: Option<Vec<&'a str>>,
    #[builder(setter(into, strip_option), default)]
    pub gitignore: Option<bool>,
    #[builder(setter(into, strip_option), default)]
    pub include: Option<Vec<&'a str>>,
    #[builder(setter(into, strip_option), default)]
    pub no_cache: Option<bool>,
    /// Resolve the address's git ref live, ignoring the workspace lockfile: neither read a pinned value nor record one.
    /// A DAG address is unaffected: its module evaluates as usual.
    #[builder(setter(into, strip_option), default)]
    pub no_lock: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct AddressGitRefOpts {
    /// Resolve the address's git ref live, ignoring the workspace lockfile: neither read a pinned value nor record one.
    /// A DAG address is unaffected: its module evaluates as usual.
    #[builder(setter(into, strip_option), default)]
    pub no_lock: Option<bool>,
}
impl IntoID<Id> for Address {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Address {
    fn graphql_type() -> &'static str {
        "Address"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Address {
    /// A unique identifier for this Address.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The address value
    pub async fn value(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("value");
        query.execute(self.graphql_client.clone()).await
    }
    /// Load a container from the address.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn container(&self) -> Container {
        let query = self.selection.select("container");
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Load a container from the address.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn container_opts(&self, opts: AddressContainerOpts) -> Container {
        let mut query = self.selection.select("container");
        if let Some(no_lock) = opts.no_lock {
            query = query.arg("noLock", no_lock);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Load a directory from the address.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn directory(&self) -> Directory {
        let query = self.selection.select("directory");
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Load a directory from the address.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn directory_opts<'a>(&self, opts: AddressDirectoryOpts<'a>) -> Directory {
        let mut query = self.selection.select("directory");
        if let Some(exclude) = opts.exclude {
            query = query.arg("exclude", exclude);
        }
        if let Some(include) = opts.include {
            query = query.arg("include", include);
        }
        if let Some(gitignore) = opts.gitignore {
            query = query.arg("gitignore", gitignore);
        }
        if let Some(no_cache) = opts.no_cache {
            query = query.arg("noCache", no_cache);
        }
        if let Some(no_lock) = opts.no_lock {
            query = query.arg("noLock", no_lock);
        }
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Load a file from the address.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn file(&self) -> File {
        let query = self.selection.select("file");
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Load a file from the address.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn file_opts<'a>(&self, opts: AddressFileOpts<'a>) -> File {
        let mut query = self.selection.select("file");
        if let Some(exclude) = opts.exclude {
            query = query.arg("exclude", exclude);
        }
        if let Some(include) = opts.include {
            query = query.arg("include", include);
        }
        if let Some(gitignore) = opts.gitignore {
            query = query.arg("gitignore", gitignore);
        }
        if let Some(no_cache) = opts.no_cache {
            query = query.arg("noCache", no_cache);
        }
        if let Some(no_lock) = opts.no_lock {
            query = query.arg("noLock", no_lock);
        }
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Load a git ref (branch, tag or commit) from the address.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn git_ref(&self) -> GitRef {
        let query = self.selection.select("gitRef");
        GitRef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Load a git ref (branch, tag or commit) from the address.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn git_ref_opts(&self, opts: AddressGitRefOpts) -> GitRef {
        let mut query = self.selection.select("gitRef");
        if let Some(no_lock) = opts.no_lock {
            query = query.arg("noLock", no_lock);
        }
        GitRef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Load a git repository from the address.
    pub fn git_repository(&self) -> GitRepository {
        let query = self.selection.select("gitRepository");
        GitRepository {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Load a secret from the address.
    pub fn secret(&self) -> Secret {
        let query = self.selection.select("secret");
        Secret {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Load a service from the address.
    pub fn service(&self) -> Service {
        let query = self.selection.select("service");
        Service {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Load a local socket from the address.
    pub fn socket(&self) -> Socket {
        let query = self.selection.select("socket");
        Socket {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Load a volume from the address.
    pub fn volume(&self) -> Volume {
        let query = self.selection.select("volume");
        Volume {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Load a workspace from a module reference.
    pub fn workspace(&self) -> Workspace {
        let query = self.selection.select("workspace");
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for Address {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Agent {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct AgentSendOpts<'a> {
    /// Ordered TEXT, IMAGE, AUDIO, or DOCUMENT user content blocks. File inputs are resolved and all content is validated before enqueueing. Pass an empty message for media-only sends.
    #[builder(setter(into, strip_option), default)]
    pub content: Option<Vec<LlmContentBlockInput>>,
    /// The ref of a message in the SENDER's own mailbox this send answers (e.g. "#3", from its attribution header). The recipient sees the two paired, and awaiters of the replied-to message resolve with this reply immediately instead of at the sender's turn end.
    #[builder(setter(into, strip_option), default)]
    pub reply_to: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct AgentPauseOpts {
    /// Preempt the in-flight step instead of letting it finish. All completed steps are kept and the interrupted turn stays open: messages it consumed remain pending, while unconsumed mailbox messages are discarded. Resume continues the turn from the last committed step. On an idle, never-started, or failed agent there is nothing to preempt, so this is a plain pause.
    #[builder(setter(into, strip_option), default)]
    pub interrupt: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct AgentNotifyOpts {
    /// The lifecycle states that fire an event. IDLE events carry the turn's final reply; FAILED events carry the loop error.
    #[builder(setter(into, strip_option), default)]
    pub on: Option<Vec<AgentState>>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct AgentStopOpts {
    /// Cancel the loop immediately instead of letting an in-flight step finish. Either way the completed steps are preserved in the snapshot.
    #[builder(setter(into, strip_option), default)]
    pub kill: Option<bool>,
}
impl IntoID<Id> for Agent {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Agent {
    fn graphql_type() -> &'static str {
        "Agent"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Agent {
    /// A unique identifier for this Agent.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The agent that spawned this agent, or null for a root agent.
    pub async fn parent(&self) -> Result<Option<Agent>, DaggerError> {
        let query = self.selection.select("parent");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| Agent {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Agent"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// Display label for the agent; carries no identity.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// The opaque runtime handle minted by the spawn that created this agent.
    /// It is the same value the agent's loop span publishes as dagger.io/agent.id, so a client can correlate the agent with what it discovers in the trace. Two spawns of an identical composition have different handles; a display name is shared freely.
    /// The handle is a capability: any client of the engine that holds it can address the live agent with the top-level agent(handle:) lookup.
    pub async fn handle(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("handle");
        query.execute(self.graphql_client.clone()).await
    }
    /// Computed lifecycle state; never stored.
    /// An agent that was never started reports IDLE: its mailbox is empty and no turn is open.
    pub async fn state(&self) -> Result<AgentState, DaggerError> {
        let query = self.selection.select("state");
        query.execute(self.graphql_client.clone()).await
    }
    /// Why the loop failed, for a FAILED agent; empty otherwise.
    /// The snapshot holds the completed prefix — send or resume retries from it.
    pub async fn error(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("error");
        query.execute(self.graphql_client.clone()).await
    }
    /// The conversation the agent was spawned from: the tools, workspace and message history its loop started with.
    /// Fixed by the spawn; stepping does not move it (see snapshot for the latest committed step). Its workspace is the baseline the agent's own changes are measured from.
    /// For an agent restored under a handle, this is the conversation it was restored from.
    /// Only the session that owns the agent may read it: the conversation is bound to that session's resources. Another session can read the agent's current conversation, not its seed, with messages or transcript.
    pub fn seed(&self) -> Llm {
        let query = self.selection.select("seed");
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The conversation as of the last committed step: immutable, branchable, persistable.
    /// The seed conversation if the agent never stepped.
    /// Branching from it does not affect the agent.
    /// Only the session that owns the agent may read it: the conversation is bound to that session's resources. From another session, read the conversation's data with messages or transcript instead.
    pub fn snapshot(&self) -> Llm {
        let query = self.selection.select("snapshot");
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The conversation's message history as of the last committed step, as structured messages: what snapshot's messages would return.
    /// The seed conversation's messages if the agent never stepped. Unlike snapshot, readable from any session that holds the agent, including one that looked it up with the top-level agent(handle:).
    /// Not to be confused with message(ref:), which looks up one message sent to the agent's mailbox.
    pub async fn messages(&self) -> Result<Vec<LlmMessage>, DaggerError> {
        let query = self.selection.select("messages");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| LlmMessage {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("LLMMessage"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// The message history as of the last committed step, rendered as a plain-text transcript: what snapshot's transcript would return.
    /// Readable from any session that holds the agent, like messages.
    pub async fn transcript(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("transcript");
        query.execute(self.graphql_client.clone()).await
    }
    /// The text of the model's most recent reply as of the last committed step: what snapshot's lastReply would return.
    /// Readable from any session that holds the agent, like messages.
    pub async fn last_reply(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("lastReply");
        query.execute(self.graphql_client.clone()).await
    }
    /// The cumulative token usage of the conversation as of the last committed step, summed across every API call: what snapshot's tokenUsage would return.
    /// Readable from any session that holds the agent, like messages.
    pub fn token_usage(&self) -> LlmTokenUsage {
        let query = self.selection.select("tokenUsage");
        LlmTokenUsage {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Enqueue a message, on the record: it is consumed at a step boundary, appends to the agent's history, and steers the running turn or opens a new one.
    /// Never blocks, never drops; concurrent sends queue in order.
    /// The returned message is pinned through the message lookup field, so its handle is re-addressable from any request in the session: cancel a response request and request it again freely.
    /// Sending to a never-started agent starts it (signal-with-start). Sending to a stopped agent restarts the same instance from its last committed snapshot. Sending to a paused or failed agent enqueues with QUEUED delivery, to be drained by a resume.
    ///
    /// # Arguments
    ///
    /// * `message` - The message text, appended to the agent's history as a prompt when a turn consumes it. When content is supplied, nonempty text precedes those blocks in the same user message.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn send(&self, message: impl Into<String>) -> Result<AgentMessage, DaggerError> {
        let mut query = self.selection.select("send");
        query = query.arg("message", message.into());
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(AgentMessage {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("AgentMessage"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// Enqueue a message, on the record: it is consumed at a step boundary, appends to the agent's history, and steers the running turn or opens a new one.
    /// Never blocks, never drops; concurrent sends queue in order.
    /// The returned message is pinned through the message lookup field, so its handle is re-addressable from any request in the session: cancel a response request and request it again freely.
    /// Sending to a never-started agent starts it (signal-with-start). Sending to a stopped agent restarts the same instance from its last committed snapshot. Sending to a paused or failed agent enqueues with QUEUED delivery, to be drained by a resume.
    ///
    /// # Arguments
    ///
    /// * `message` - The message text, appended to the agent's history as a prompt when a turn consumes it. When content is supplied, nonempty text precedes those blocks in the same user message.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn send_opts<'a>(
        &self,
        message: impl Into<String>,
        opts: AgentSendOpts<'a>,
    ) -> Result<AgentMessage, DaggerError> {
        let mut query = self.selection.select("send");
        query = query.arg("message", message.into());
        if let Some(reply_to) = opts.reply_to {
            query = query.arg("replyTo", reply_to);
        }
        if let Some(content) = opts.content {
            query = query.arg("content", content);
        }
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(AgentMessage {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("AgentMessage"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// Look up a previously sent message by its ref.
    /// This is the lookup send pins its result's identity through: the returned handle's ID is an honest, replayable chain, addressable from any request in the session (the cancel-and-request-again contract).
    /// Fails if the agent has no runtime entry in this session, or no record of the given ref.
    ///
    /// # Arguments
    ///
    /// * `r#ref` - The message's short ref within this agent's runtime, e.g. "#3": the token its attribution header shows and a reply's replyTo names. A bare ordinal ("3") is accepted too.
    pub fn message(&self, r#ref: impl Into<String>) -> AgentMessage {
        let mut query = self.selection.select("message");
        query = query.arg("ref", r#ref.into());
        AgentMessage {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Stop draining the mailbox once the in-flight step completes, or immediately with interrupt.
    /// Pause takes priority over pending work: a mid-turn pause suspends the turn, which resume continues. Messages sent while paused enqueue with QUEUED delivery until a resume.
    /// Pausing a never-started agent leaves it paused for its eventual resume; pausing a failed agent is allowed (resume decides the retry); pausing a stopped agent fails.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn pause(&self) -> Result<Agent, DaggerError> {
        let query = self.selection.select("pause");
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(Agent {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Agent"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// Stop draining the mailbox once the in-flight step completes, or immediately with interrupt.
    /// Pause takes priority over pending work: a mid-turn pause suspends the turn, which resume continues. Messages sent while paused enqueue with QUEUED delivery until a resume.
    /// Pausing a never-started agent leaves it paused for its eventual resume; pausing a failed agent is allowed (resume decides the retry); pausing a stopped agent fails.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn pause_opts(&self, opts: AgentPauseOpts) -> Result<Agent, DaggerError> {
        let mut query = self.selection.select("pause");
        if let Some(interrupt) = opts.interrupt {
            query = query.arg("interrupt", interrupt);
        }
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(Agent {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Agent"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// Resume draining the mailbox: a suspended turn continues from the last committed step, and queued messages drain.
    /// Resuming a never-started agent starts its evaluation loop, detached from the calling request: it steps the conversation while input is pending, then idles awaiting further lifecycle operations. Resuming a FAILED agent retries its pending step. Resuming a STOPPED agent relaunches the same instance from its last committed snapshot.
    /// No-op on a running or idle agent.
    pub async fn resume(&self) -> Result<Agent, DaggerError> {
        let query = self.selection.select("resume");
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(Agent {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Agent"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// Block until the agent settles: IDLE, FAILED, or STOPPED. Read which from state afterwards.
    /// Unlike waiting for one exact state, this cannot hang merely because the agent settled in a different outcome.
    pub async fn wait(&self) -> Result<Agent, DaggerError> {
        let query = self.selection.select("wait");
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(Agent {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Agent"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// Subscribe another agent to this agent's lifecycle: each transition into one of the given states enqueues an event message to the subscriber — steering its open turn, or waking it if idle, like any other message.
    /// This is how a supervisor hears every completion and failure without polling or blocking: subscribe at spawn time, keep working, and events arrive as attributed messages.
    /// Events never relaunch a stopped subscriber, and an already-reached state fires immediately at subscribe time, so a fast agent settling before the subscription lands is not missed.
    /// A restored agent that nothing has sent to, started, or resumed yet is the exception: its state was reached in the session it was restored from, so subscribing to it announces nothing until it next transitions. This is how a restore reinstalls recorded subscriptions without waking their subscribers.
    /// Idempotent per subscriber; re-subscribing replaces the state set.
    ///
    /// # Arguments
    ///
    /// * `subscriber` - The agent to deliver event messages to. You must hold its handle: subscriptions are capability-based like everything else.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn notify(&self, subscriber: impl IntoID<Id>) -> Result<Agent, DaggerError> {
        let mut query = self.selection.select("notify");
        query = query.arg_lazy(
            "subscriber",
            Box::new(move || {
                let subscriber = subscriber.clone();
                Box::pin(async move { subscriber.into_id().await.unwrap().quote() })
            }),
        );
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(Agent {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Agent"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// Subscribe another agent to this agent's lifecycle: each transition into one of the given states enqueues an event message to the subscriber — steering its open turn, or waking it if idle, like any other message.
    /// This is how a supervisor hears every completion and failure without polling or blocking: subscribe at spawn time, keep working, and events arrive as attributed messages.
    /// Events never relaunch a stopped subscriber, and an already-reached state fires immediately at subscribe time, so a fast agent settling before the subscription lands is not missed.
    /// A restored agent that nothing has sent to, started, or resumed yet is the exception: its state was reached in the session it was restored from, so subscribing to it announces nothing until it next transitions. This is how a restore reinstalls recorded subscriptions without waking their subscribers.
    /// Idempotent per subscriber; re-subscribing replaces the state set.
    ///
    /// # Arguments
    ///
    /// * `subscriber` - The agent to deliver event messages to. You must hold its handle: subscriptions are capability-based like everything else.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn notify_opts(
        &self,
        subscriber: impl IntoID<Id>,
        opts: AgentNotifyOpts,
    ) -> Result<Agent, DaggerError> {
        let mut query = self.selection.select("notify");
        query = query.arg_lazy(
            "subscriber",
            Box::new(move || {
                let subscriber = subscriber.clone();
                Box::pin(async move { subscriber.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(on) = opts.on {
            query = query.arg("on", on);
        }
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(Agent {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Agent"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// Release the agent's runtime. The tombstone (state, snapshot) stays readable for the rest of the session.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn stop(&self) -> Result<Agent, DaggerError> {
        let query = self.selection.select("stop");
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(Agent {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Agent"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// Release the agent's runtime. The tombstone (state, snapshot) stays readable for the rest of the session.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn stop_opts(&self, opts: AgentStopOpts) -> Result<Agent, DaggerError> {
        let mut query = self.selection.select("stop");
        if let Some(kill) = opts.kill {
            query = query.arg("kill", kill);
        }
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(Agent {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Agent"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// Replace this instance's committed conversation with the given one, keeping the entry: identity, mailbox, and lifecycle state are untouched. A paused suspended turn is abandoned and its consumed messages are resolved before replacement.
    /// This is the continuity verb. Compaction, a workspace rebind, a model change, or rewinding an interrupted prompt produce a new conversation value for the SAME agent; reseed swaps it in place, where a stop-and-respawn would mint a successor instance and split the agent across two roster entries. It is the client-facing form of what a continuation tool already does mid-turn: the agent adopts a new conversation without changing who it is.
    /// The next turn continues from the reseeded conversation, and queued messages drain onto it. A FAILED agent keeps its error — resume retries from the new conversation.
    /// Fails if the instance has no runtime entry in this session (only a spawned or re-hydrated instance holds a conversation to replace), if a step is in flight, or if the agent is stopped.
    ///
    /// # Arguments
    ///
    /// * `conversation` - The conversation that becomes the agent's committed history, replacing the current one.
    pub async fn reseed(&self, conversation: impl IntoID<Id>) -> Result<Agent, DaggerError> {
        let mut query = self.selection.select("reseed");
        query = query.arg_lazy(
            "conversation",
            Box::new(move || {
                let conversation = conversation.clone();
                Box::pin(async move { conversation.into_id().await.unwrap().quote() })
            }),
        );
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(Agent {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Agent"),
            graphql_client: self.graphql_client.clone(),
        })
    }
}
impl Node for Agent {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct AgentMessage {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for AgentMessage {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for AgentMessage {
    fn graphql_type() -> &'static str {
        "AgentMessage"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl AgentMessage {
    /// A unique identifier for this AgentMessage.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// How the message conclusively landed: opened a new turn (STARTED), was absorbed into the running turn at a step boundary (STEERED), or queued behind it (QUEUED).
    /// Blocks until provider or native lifecycle evidence is conclusive. Once recorded, the result or cancellation error is immutable.
    pub async fn delivery(&self) -> Result<AgentMessageDelivery, DaggerError> {
        let query = self.selection.select("delivery");
        query.execute(self.graphql_client.clone()).await
    }
    /// Replace the text of a message you sent, keeping its ref, queue position and content blocks.
    /// Returns true if edited, false if the agent already took the message from its mailbox or discarded it. Edits never enqueue another message. Conversation history and already resolved replies are unchanged.
    /// Only the original sender can edit pending mail. Non-agent callers share the user identity. Lifecycle events cannot be edited.
    ///
    /// # Arguments
    ///
    /// * `message` - Replacement for the message argument of send. Pass an empty string to clear the text.
    pub async fn edit(&self, message: impl Into<String>) -> Result<bool, DaggerError> {
        let mut query = self.selection.select("edit");
        query = query.arg("message", message.into());
        query.execute(self.graphql_client.clone()).await
    }
    /// The message's short ref within the receiving agent's runtime, e.g. "#3".
    /// This is the deterministic token the recipient's attribution header shows and a reply's replyTo names — quote it when telling the recipient what to answer.
    pub async fn r#ref(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("ref");
        query.execute(self.graphql_client.clone()).await
    }
    /// Block until this message is answered, and return the answer: an explicit reply (a send whose replyTo names this message), or the final reply of the turn that consumed it, whichever comes first.
    /// Idempotent: cancel and request the response again freely; concurrent waiters share the result.
    /// Fails if the agent stops before the message resolves. On a failed agent it projects the failure — but the message stays pending, so after a resume consumes it, requesting the response again returns the real reply.
    /// Refused when called from inside an agent turn whose wait would deadlock: turns should not block on other agents — send without awaiting, and the reply arrives as a message.
    pub async fn response(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("response");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for AgentMessage {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Artifact {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ArtifactUriOpts {
    /// Include the workspace Git address and commit.
    #[builder(setter(into, strip_option), default)]
    pub absolute: Option<bool>,
}
impl IntoID<Id> for Artifact {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Artifact {
    fn graphql_type() -> &'static str {
        "Artifact"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Artifact {
    /// A unique identifier for this Artifact.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The GraphQL type name of the artifact value.
    pub async fn type_name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("typeName");
        query.execute(self.graphql_client.clone()).await
    }
    /// A module load failure, or an empty string if discovery succeeded.
    pub async fn load_error(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("loadError");
        query.execute(self.graphql_client.clone()).await
    }
    /// The arguments accepted by the artifact field.
    pub async fn arguments(&self) -> Result<Vec<FunctionArg>, DaggerError> {
        let query = self.selection.select("arguments");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| FunctionArg {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("FunctionArg"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// The description of the field that supplies this artifact.
    pub async fn description(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("description");
        query.execute(self.graphql_client.clone()).await
    }
    /// The workspace this artifact was discovered in; its address is relative to it. Null for an artifact without a workspace, such as one of an LLM's bound tool objects (see LLM.artifacts).
    pub async fn workspace(&self) -> Result<Option<Workspace>, DaggerError> {
        let query = self.selection.select("workspace");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| Workspace {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Workspace"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// The DAG address of this matrix row, such as dag://#GolangTest.test&golang-test=TestFoo.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn uri(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("uri");
        query.execute(self.graphql_client.clone()).await
    }
    /// The DAG address of this matrix row, such as dag://#GolangTest.test&golang-test=TestFoo.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn uri_opts(&self, opts: ArtifactUriOpts) -> Result<String, DaggerError> {
        let mut query = self.selection.select("uri");
        if let Some(absolute) = opts.absolute {
            query = query.arg("absolute", absolute);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// The installed module name.
    pub async fn module_name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("moduleName");
        query.execute(self.graphql_client.clone()).await
    }
    /// Ordered, literal fields to follow. Workspace main targets use their shorthand.
    pub async fn path(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("path");
        query.execute(self.graphql_client.clone()).await
    }
    /// The keys that select this row in its matrix.
    pub async fn dimension_keys(&self) -> Result<Vec<ArtifactDimensionKey>, DaggerError> {
        let query = self.selection.select("dimensionKeys");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| ArtifactDimensionKey {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("ArtifactDimensionKey"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// The directives carried by this artifact.
    pub async fn directives(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("directives");
        query.execute(self.graphql_client.clone()).await
    }
    /// Evaluate the target in the workspace that supplied this artifact.
    ///
    /// # Arguments
    ///
    /// * `arguments` - Field arguments as a JSON object.
    pub fn value(&self, arguments: Json) -> NodeClient {
        let mut query = self.selection.select("value");
        query = query.arg("arguments", arguments);
        NodeClient {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for Artifact {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct ArtifactDimension {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for ArtifactDimension {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for ArtifactDimension {
    fn graphql_type() -> &'static str {
        "ArtifactDimension"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl ArtifactDimension {
    /// A unique identifier for this ArtifactDimension.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// How this dimension gets its keys.
    pub async fn kind(&self) -> Result<ArtifactDimensionKind, DaggerError> {
        let query = self.selection.select("kind");
        query.execute(self.graphql_client.clone()).await
    }
    /// The collection type, or null for a static dimension.
    pub async fn collection_type(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("collectionType");
        query.execute(self.graphql_client.clone()).await
    }
    /// The identifier of this matrix dimension.
    pub async fn identifier(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("identifier");
        query.execute(self.graphql_client.clone()).await
    }
    /// Short name used to select this dimension.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// Qualified name used when the short name is ambiguous.
    pub async fn qualified_name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("qualifiedName");
        query.execute(self.graphql_client.clone()).await
    }
    /// The collection item or artifact type name, or empty for the module dimension.
    pub async fn item_type(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("itemType");
        query.execute(self.graphql_client.clone()).await
    }
    /// The collection key argument name, or name for a static dimension.
    pub async fn key_name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("keyName");
        query.execute(self.graphql_client.clone()).await
    }
    /// The collection key argument description, or empty for a static dimension.
    pub async fn key_description(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("keyDescription");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for ArtifactDimension {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct ArtifactDimensionKey {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for ArtifactDimensionKey {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for ArtifactDimensionKey {
    fn graphql_type() -> &'static str {
        "ArtifactDimensionKey"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl ArtifactDimensionKey {
    /// A unique identifier for this ArtifactDimensionKey.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The dimension identifier, fixed across the workspace schema.
    pub async fn dimension(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("dimension");
        query.execute(self.graphql_client.clone()).await
    }
    /// The dimension item's key.
    pub async fn key(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("key");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for ArtifactDimensionKey {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct ArtifactMatrix {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for ArtifactMatrix {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for ArtifactMatrix {
    fn graphql_type() -> &'static str {
        "ArtifactMatrix"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl ArtifactMatrix {
    /// A unique identifier for this ArtifactMatrix.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The exact number of selected artifacts in this matrix. Resolves collection keys.
    pub async fn count(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("count");
        query.execute(self.graphql_client.clone()).await
    }
    /// The full matrix name.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// The shared description of the selected schema fields, or an empty string if their descriptions differ.
    pub async fn description(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("description");
        query.execute(self.graphql_client.clone()).await
    }
    /// The sorted dimension identifiers for this matrix, including dimensions of empty collections.
    pub async fn dimensions(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("dimensions");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for ArtifactMatrix {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Artifacts {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ArtifactsFilterDirectivesOpts {
    /// Remove the matching artifacts instead.
    #[builder(setter(into, strip_option), default)]
    pub exclude: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ArtifactsFilterParentTypesOpts {
    /// Remove the matching artifacts instead.
    #[builder(setter(into, strip_option), default)]
    pub exclude: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ArtifactsFilterParentDirectivesOpts {
    /// Remove the matching artifacts instead.
    #[builder(setter(into, strip_option), default)]
    pub exclude: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ArtifactsFilterTypesOpts {
    /// Remove the matching artifacts instead.
    #[builder(setter(into, strip_option), default)]
    pub exclude: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ArtifactsFilterDimensionsOpts {
    /// Remove artifacts with any listed dimension.
    #[builder(setter(into, strip_option), default)]
    pub exclude: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ArtifactsDimensionsOpts {
    /// Include dimensions of selected matrices with no rows.
    #[builder(setter(into, strip_option), default)]
    pub all: Option<bool>,
}
impl IntoID<Id> for Artifacts {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Artifacts {
    fn graphql_type() -> &'static str {
        "Artifacts"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Artifacts {
    /// A unique identifier for this Artifacts.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Convert the selection to expertise without running the functions. Each must take one LLM! argument and return LLM!; any other arguments must be optional or auto-filled. Agent arguments receive the agent that owns the conversation. A module load failure fails with its load error.
    pub async fn as_expertise(&self) -> Result<Vec<Expertise>, DaggerError> {
        let query = self.selection.select("asExpertise");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| Expertise {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("Expertise"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Convert the selection to Generators without running them. Fail if any artifact is not a Generator. Module load failures are skipped: generating can repair them.
    pub async fn as_generators(&self) -> Result<Vec<Generator>, DaggerError> {
        let query = self.selection.select("asGenerators");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| Generator {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("Generator"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Convert the selection to Checks. Fail if any artifact is not a Check. A module load failure is a Check that fails with its load error. Does not apply command filters or run the checks.
    pub async fn as_checks(&self) -> Result<Vec<Check>, DaggerError> {
        let query = self.selection.select("asChecks");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| Check {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("Check"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Convert the selection to Changesets. Fail if any artifact is not a Changeset; a module load failure fails with its load error. Does not apply command filters.
    pub async fn as_changesets(&self) -> Result<Vec<Changeset>, DaggerError> {
        let query = self.selection.select("asChangesets");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| Changeset {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("Changeset"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Convert the selection to Services. Fail if any artifact is not a Service; a module load failure fails with its load error. Does not apply command filters or start the services.
    pub async fn as_services(&self) -> Result<Vec<Service>, DaggerError> {
        let query = self.selection.select("asServices");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| Service {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("Service"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Evaluate the selected artifacts and return their MacContainer values. Fails if a selected artifact has another type or its module cannot load.
    pub async fn as_mac_containers(&self) -> Result<Vec<MacContainer>, DaggerError> {
        let query = self.selection.select("asMacContainers");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| MacContainer {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("MacContainer"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// List dimensions on the selected schema paths, including empty collections. Does not read runtime values.
    pub async fn dimension_definitions(&self) -> Result<Vec<ArtifactDimension>, DaggerError> {
        let query = self.selection.select("dimensionDefinitions");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| ArtifactDimension {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("ArtifactDimension"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// List the modules represented in this selection without evaluating artifact values.
    pub async fn modules(&self) -> Result<Vec<Module>, DaggerError> {
        let query = self.selection.select("modules");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| Module {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("Module"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// List concrete type definitions represented in this selection, sorted by name with no duplicates.
    pub async fn types(&self) -> Result<Vec<TypeDef>, DaggerError> {
        let query = self.selection.select("types");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| TypeDef {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("TypeDef"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Keep artifacts with any listed directive. Does not filter by type or workspace settings.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn filter_directives(&self, directives: Vec<impl Into<String>>) -> Artifacts {
        let mut query = self.selection.select("filterDirectives");
        query = query.arg(
            "directives",
            directives
                .into_iter()
                .map(|i| i.into())
                .collect::<Vec<String>>(),
        );
        Artifacts {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Keep artifacts with any listed directive. Does not filter by type or workspace settings.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn filter_directives_opts(
        &self,
        directives: Vec<impl Into<String>>,
        opts: ArtifactsFilterDirectivesOpts,
    ) -> Artifacts {
        let mut query = self.selection.select("filterDirectives");
        query = query.arg(
            "directives",
            directives
                .into_iter()
                .map(|i| i.into())
                .collect::<Vec<String>>(),
        );
        if let Some(exclude) = opts.exclude {
            query = query.arg("exclude", exclude);
        }
        Artifacts {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Keep artifacts whose immediate parent has any listed object type. Artifacts without a typed parent do not match.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn filter_parent_types(&self, types: Vec<impl Into<String>>) -> Artifacts {
        let mut query = self.selection.select("filterParentTypes");
        query = query.arg(
            "types",
            types.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        Artifacts {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Keep artifacts whose immediate parent has any listed object type. Artifacts without a typed parent do not match.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn filter_parent_types_opts(
        &self,
        types: Vec<impl Into<String>>,
        opts: ArtifactsFilterParentTypesOpts,
    ) -> Artifacts {
        let mut query = self.selection.select("filterParentTypes");
        query = query.arg(
            "types",
            types.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        if let Some(exclude) = opts.exclude {
            query = query.arg("exclude", exclude);
        }
        Artifacts {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Keep artifacts whose immediate parent has any listed directive. Artifacts without a parent do not match.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn filter_parent_directives(&self, directives: Vec<impl Into<String>>) -> Artifacts {
        let mut query = self.selection.select("filterParentDirectives");
        query = query.arg(
            "directives",
            directives
                .into_iter()
                .map(|i| i.into())
                .collect::<Vec<String>>(),
        );
        Artifacts {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Keep artifacts whose immediate parent has any listed directive. Artifacts without a parent do not match.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn filter_parent_directives_opts(
        &self,
        directives: Vec<impl Into<String>>,
        opts: ArtifactsFilterParentDirectivesOpts,
    ) -> Artifacts {
        let mut query = self.selection.select("filterParentDirectives");
        query = query.arg(
            "directives",
            directives
                .into_iter()
                .map(|i| i.into())
                .collect::<Vec<String>>(),
        );
        if let Some(exclude) = opts.exclude {
            query = query.arg("exclude", exclude);
        }
        Artifacts {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Remove artifacts selected by a DAG address. Retain the collection view.
    pub fn without_uri(&self, uri: impl Into<String>) -> Artifacts {
        let mut query = self.selection.select("withoutUri");
        query = query.arg("uri", uri.into());
        Artifacts {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Keep artifacts of any listed concrete GraphQL type.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn filter_types(&self, types: Vec<impl Into<String>>) -> Artifacts {
        let mut query = self.selection.select("filterTypes");
        query = query.arg(
            "types",
            types.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        Artifacts {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Keep artifacts of any listed concrete GraphQL type.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn filter_types_opts(
        &self,
        types: Vec<impl Into<String>>,
        opts: ArtifactsFilterTypesOpts,
    ) -> Artifacts {
        let mut query = self.selection.select("filterTypes");
        query = query.arg(
            "types",
            types.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        if let Some(exclude) = opts.exclude {
            query = query.arg("exclude", exclude);
        }
        Artifacts {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Match one complete, ordered field sequence exactly.
    pub fn filter_path(&self, path: Vec<impl Into<String>>) -> Artifacts {
        let mut query = self.selection.select("filterPath");
        query = query.arg(
            "path",
            path.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        Artifacts {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Keep paths that match a glob pattern. A literal path matches exactly. Both module-qualified and workspace main paths match.
    pub fn filter_path_pattern(&self, pattern: impl Into<String>) -> Artifacts {
        let mut query = self.selection.select("filterPathPattern");
        query = query.arg("pattern", pattern.into());
        Artifacts {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Keep artifacts selected through any listed dimension.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn filter_dimensions(&self, dimensions: Vec<impl Into<String>>) -> Artifacts {
        let mut query = self.selection.select("filterDimensions");
        query = query.arg(
            "dimensions",
            dimensions
                .into_iter()
                .map(|i| i.into())
                .collect::<Vec<String>>(),
        );
        Artifacts {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Keep artifacts selected through any listed dimension.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn filter_dimensions_opts(
        &self,
        dimensions: Vec<impl Into<String>>,
        opts: ArtifactsFilterDimensionsOpts,
    ) -> Artifacts {
        let mut query = self.selection.select("filterDimensions");
        query = query.arg(
            "dimensions",
            dimensions
                .into_iter()
                .map(|i| i.into())
                .collect::<Vec<String>>(),
        );
        if let Some(exclude) = opts.exclude {
            query = query.arg("exclude", exclude);
        }
        Artifacts {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Keep artifacts with any listed key in this dimension. Replace collection references with matching subsets. Skip absent keys and leave the source view unchanged.
    pub fn filter_dimension_keys(
        &self,
        dimension: impl Into<String>,
        keys: Vec<impl Into<String>>,
    ) -> Artifacts {
        let mut query = self.selection.select("filterDimensionKeys");
        query = query.arg("dimension", dimension.into());
        query = query.arg(
            "keys",
            keys.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        Artifacts {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Select artifacts by matrix, field path, type, and dimension keys.
    ///
    /// # Arguments
    ///
    /// * `uri` - A matrix link or a path selector.
    pub fn filter_uri(&self, uri: impl Into<String>) -> Artifacts {
        let mut query = self.selection.select("filterUri");
        query = query.arg("uri", uri.into());
        Artifacts {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// List the dimensions of the selected matrix rows.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn dimensions(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("dimensions");
        query.execute(self.graphql_client.clone()).await
    }
    /// List the dimensions of the selected matrix rows.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn dimensions_opts(
        &self,
        opts: ArtifactsDimensionsOpts,
    ) -> Result<Vec<String>, DaggerError> {
        let mut query = self.selection.select("dimensions");
        if let Some(all) = opts.all {
            query = query.arg("all", all);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// List keys represented in this selection for the given dimension, sorted with no duplicates.
    pub async fn dimension_keys(
        &self,
        dimension: impl Into<String>,
    ) -> Result<Vec<String>, DaggerError> {
        let mut query = self.selection.select("dimensionKeys");
        query = query.arg("dimension", dimension.into());
        query.execute(self.graphql_client.clone()).await
    }
    /// List matrices from the selected schema, including empty collections, without resolving collection keys. Module load failures have no matrix.
    pub async fn matrices(&self) -> Result<Vec<ArtifactMatrix>, DaggerError> {
        let query = self.selection.select("matrices");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| ArtifactMatrix {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("ArtifactMatrix"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// List artifact descriptions with their collection view. Discover collection keys without evaluating leaf values.
    pub async fn items(&self) -> Result<Vec<Artifact>, DaggerError> {
        let query = self.selection.select("items");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| Artifact {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("Artifact"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Require exactly one artifact from the selected items snapshot; fail if there are zero or multiple matches.
    pub fn one(&self) -> Artifact {
        let query = self.selection.select("one");
        Artifact {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The DAG address that selects this whole selection: filterUri(uri) selects the same set.
    pub async fn uri(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("uri");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for Artifacts {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct CacheVolume {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for CacheVolume {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for CacheVolume {
    fn graphql_type() -> &'static str {
        "CacheVolume"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl CacheVolume {
    /// A unique identifier for this CacheVolume.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for CacheVolume {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Changeset {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ChangesetFilterOpts<'a> {
    /// Exclude changes at paths matching these patterns.
    #[builder(setter(into, strip_option), default)]
    pub exclude: Option<Vec<&'a str>>,
    /// Only include changes at paths matching these patterns. Empty includes all paths.
    #[builder(setter(into, strip_option), default)]
    pub include: Option<Vec<&'a str>>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ChangesetWithChangesetOpts {
    /// What to do on a merge conflict
    #[builder(setter(into, strip_option), default)]
    pub on_conflict: Option<ChangesetMergeConflict>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ChangesetWithChangesetsOpts {
    /// What to do on a merge conflict
    #[builder(setter(into, strip_option), default)]
    pub on_conflict: Option<ChangesetsMergeConflict>,
}
impl IntoID<Id> for Changeset {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Changeset {
    fn graphql_type() -> &'static str {
        "Changeset"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Changeset {
    /// A unique identifier for this Changeset.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Force evaluation in the engine.
    pub async fn sync(&self) -> Result<Changeset, DaggerError> {
        let query = self.selection.select("sync");
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(Changeset {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Changeset"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// Select changes matching the supplied glob patterns, preserving their original baseline.
    /// Includes additions, modifications, and deletions. Selecting only one side of a rename yields an addition or deletion.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn filter(&self) -> Changeset {
        let query = self.selection.select("filter");
        Changeset {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Select changes matching the supplied glob patterns, preserving their original baseline.
    /// Includes additions, modifications, and deletions. Selecting only one side of a rename yields an addition or deletion.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn filter_opts<'a>(&self, opts: ChangesetFilterOpts<'a>) -> Changeset {
        let mut query = self.selection.select("filter");
        if let Some(include) = opts.include {
            query = query.arg("include", include);
        }
        if let Some(exclude) = opts.exclude {
            query = query.arg("exclude", exclude);
        }
        Changeset {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a snapshot containing only the created and modified files
    pub fn layer(&self) -> Directory {
        let query = self.selection.select("layer");
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a Git-compatible patch of the changes
    pub fn as_patch(&self) -> File {
        let query = self.selection.select("asPatch");
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Applies the diff represented by this changeset to a path on the host.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the copied directory (e.g., "logs/").
    pub async fn export(&self, path: impl Into<String>) -> Result<String, DaggerError> {
        let mut query = self.selection.select("export");
        query = query.arg("path", path.into());
        query.execute(self.graphql_client.clone()).await
    }
    /// Returns true if the changeset is empty (i.e. there are no changes).
    pub async fn is_empty(&self) -> Result<bool, DaggerError> {
        let query = self.selection.select("isEmpty");
        query.execute(self.graphql_client.clone()).await
    }
    /// Files and directories that were added in the newer directory.
    pub async fn added_paths(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("addedPaths");
        query.execute(self.graphql_client.clone()).await
    }
    /// Files and directories that existed before and were updated in the newer directory.
    pub async fn modified_paths(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("modifiedPaths");
        query.execute(self.graphql_client.clone()).await
    }
    /// Files and directories that were removed. Directories are indicated by a trailing slash, and their child paths are not included.
    pub async fn removed_paths(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("removedPaths");
        query.execute(self.graphql_client.clone()).await
    }
    /// Structured per-path diff statistics (kind and line counts) for this changeset.
    pub async fn diff_stats(&self) -> Result<Vec<DiffStat>, DaggerError> {
        let query = self.selection.select("diffStats");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| DiffStat {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("DiffStat"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Add changes to an existing changeset
    /// By default the operation will fail in case of conflicts, for instance a file modified in both changesets. The behavior can be adjusted using onConflict argument
    ///
    /// # Arguments
    ///
    /// * `changes` - Changes to merge into the actual changeset
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_changeset(&self, changes: impl IntoID<Id>) -> Changeset {
        let mut query = self.selection.select("withChangeset");
        query = query.arg_lazy(
            "changes",
            Box::new(move || {
                let changes = changes.clone();
                Box::pin(async move { changes.into_id().await.unwrap().quote() })
            }),
        );
        Changeset {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Add changes to an existing changeset
    /// By default the operation will fail in case of conflicts, for instance a file modified in both changesets. The behavior can be adjusted using onConflict argument
    ///
    /// # Arguments
    ///
    /// * `changes` - Changes to merge into the actual changeset
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_changeset_opts(
        &self,
        changes: impl IntoID<Id>,
        opts: ChangesetWithChangesetOpts,
    ) -> Changeset {
        let mut query = self.selection.select("withChangeset");
        query = query.arg_lazy(
            "changes",
            Box::new(move || {
                let changes = changes.clone();
                Box::pin(async move { changes.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(on_conflict) = opts.on_conflict {
            query = query.arg("onConflict", on_conflict);
        }
        Changeset {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Add changes from multiple changesets using git octopus merge strategy
    /// This is more efficient than chaining multiple withChangeset calls when merging many changesets.
    /// Only FAIL and FAIL_EARLY conflict strategies are supported (octopus merge cannot use -X ours/theirs).
    ///
    /// # Arguments
    ///
    /// * `changes` - List of changesets to merge into the actual changeset
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_changesets(&self, changes: Vec<Id>) -> Changeset {
        let mut query = self.selection.select("withChangesets");
        query = query.arg("changes", changes);
        Changeset {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Add changes from multiple changesets using git octopus merge strategy
    /// This is more efficient than chaining multiple withChangeset calls when merging many changesets.
    /// Only FAIL and FAIL_EARLY conflict strategies are supported (octopus merge cannot use -X ours/theirs).
    ///
    /// # Arguments
    ///
    /// * `changes` - List of changesets to merge into the actual changeset
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_changesets_opts(
        &self,
        changes: Vec<Id>,
        opts: ChangesetWithChangesetsOpts,
    ) -> Changeset {
        let mut query = self.selection.select("withChangesets");
        query = query.arg("changes", changes);
        if let Some(on_conflict) = opts.on_conflict {
            query = query.arg("onConflict", on_conflict);
        }
        Changeset {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The older/lower snapshot to compare against.
    pub fn before(&self) -> Directory {
        let query = self.selection.select("before");
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The newer/upper snapshot.
    pub fn after(&self) -> Directory {
        let query = self.selection.select("after");
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Exportable for Changeset {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
    fn export(
        &self,
        path: impl Into<String>,
    ) -> impl core::future::Future<Output = Result<String, DaggerError>> + Send {
        let mut query = self.selection.select("export");
        query = query.arg("path", path.into());
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
impl Node for Changeset {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
impl Syncer for Changeset {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
    fn sync(&self) -> impl core::future::Future<Output = Result<Self, DaggerError>> + Send {
        let query = self.selection.select("sync");
        let proc = self.proc.clone();
        let graphql_client = self.graphql_client.clone();
        async move {
            let id: Id = query.execute(graphql_client.clone()).await?;
            Ok(Self {
                proc,
                selection: query
                    .root()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("Changeset"),
                graphql_client,
            })
        }
    }
}
#[derive(Clone)]
pub struct Check {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for Check {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Check {
    fn graphql_type() -> &'static str {
        "Check"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Check {
    /// A unique identifier for this Check.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Run the check and retain its result.
    pub fn sync(&self) -> Check {
        let query = self.selection.select("sync");
        Check {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Run the check and return whether it passes.
    pub async fn pass(&self) -> Result<bool, DaggerError> {
        let query = self.selection.select("pass");
        query.execute(self.graphql_client.clone()).await
    }
    /// Run the check and return its failure, if any.
    pub async fn error(&self) -> Result<Option<Error>, DaggerError> {
        let query = self.selection.select("error");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| Error {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Error"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// The assertion that is false when this check fails.
    pub async fn assertion(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("assertion");
        query.execute(self.graphql_client.clone()).await
    }
    /// An optional report produced by the check.
    pub async fn report(&self) -> Result<Option<Directory>, DaggerError> {
        let query = self.selection.select("report");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| Directory {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Directory"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
}
impl Node for Check {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct ClientFilesyncMirror {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for ClientFilesyncMirror {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for ClientFilesyncMirror {
    fn graphql_type() -> &'static str {
        "ClientFilesyncMirror"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl ClientFilesyncMirror {
    /// A unique identifier for this ClientFilesyncMirror.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for ClientFilesyncMirror {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Cloud {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for Cloud {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Cloud {
    fn graphql_type() -> &'static str {
        "Cloud"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Cloud {
    /// A unique identifier for this Cloud.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The trace URL for the current session
    pub async fn trace_url(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("traceUrl");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for Cloud {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct CollectionDelta {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for CollectionDelta {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for CollectionDelta {
    fn graphql_type() -> &'static str {
        "CollectionDelta"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl CollectionDelta {
    /// A unique identifier for this CollectionDelta.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Current keys absent from the original collection, in current order.
    pub async fn added_keys(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("addedKeys");
        query.execute(self.graphql_client.clone()).await
    }
    /// Original keys absent from the current collection, in original order.
    pub async fn removed_keys(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("removedKeys");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for CollectionDelta {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct CollectionTypeDef {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for CollectionTypeDef {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for CollectionTypeDef {
    fn graphql_type() -> &'static str {
        "CollectionTypeDef"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl CollectionTypeDef {
    /// A unique identifier for this CollectionTypeDef.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The type of collection keys.
    pub fn key_type(&self) -> TypeDef {
        let query = self.selection.select("keyType");
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The object type returned by get.
    pub fn value_type(&self) -> TypeDef {
        let query = self.selection.select("valueType");
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for CollectionTypeDef {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Command {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for Command {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Command {
    fn graphql_type() -> &'static str {
        "Command"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Command {
    /// A unique identifier for this Command.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The command arguments.
    pub async fn args(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("args");
        query.execute(self.graphql_client.clone()).await
    }
    /// Environment variable overrides. Other variables come from the container.
    pub async fn env(&self) -> Result<Vec<EnvVariable>, DaggerError> {
        let query = self.selection.select("env");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| EnvVariable {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("EnvVariable"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Working directory override. If unset, use the container's working directory.
    pub async fn workdir(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("workdir");
        query.execute(self.graphql_client.clone()).await
    }
    /// Whether the command has access to Dagger.
    pub async fn privileged_nesting(&self) -> Result<bool, DaggerError> {
        let query = self.selection.select("privilegedNesting");
        query.execute(self.graphql_client.clone()).await
    }
    /// Whether the command has all root capabilities.
    pub async fn insecure_root_capabilities(&self) -> Result<bool, DaggerError> {
        let query = self.selection.select("insecureRootCapabilities");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for Command {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Container {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerFromOpts<'a> {
    /// Allow HTTPS registry communication without verifying the server certificate.
    #[builder(setter(into, strip_option), default)]
    pub insecure_skip_tls_verify: Option<bool>,
    /// Ignore the workspace lockfile for this lookup.
    #[builder(setter(into, strip_option), default)]
    pub no_lock: Option<bool>,
    /// Protocol to use for registry communication.
    /// Defaults to "HTTPS". Use "HTTP" only for plain HTTP registries.
    #[builder(setter(into, strip_option), default)]
    pub protocol: Option<RegistryProtocol>,
    /// Use this provider exclusively for registry authentication during this operation.
    #[builder(setter(into, strip_option), default)]
    pub registry_auth_provider: Option<Id>,
    /// Service to use as the registry endpoint for the image address.
    /// The service will be started only for this pull.
    #[builder(setter(into, strip_option), default)]
    pub registry_service: Option<Id>,
    /// Version query used to select an image tag. The address must not contain a tag or digest.
    #[builder(setter(into, strip_option), default)]
    pub version: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerDirectoryOpts {
    /// Replace "${VAR}" or "$VAR" in the value of path according to the current environment variables defined in the container (e.g. "/$VAR/foo").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
    /// Repair symlinks that directory selection would break. Resolve targets across the root filesystem and directory or file mounts. Preserve working relative links and links that already have no target. Cache, volume, tmpfs, secret, and socket mounts cause an error if selection, a resolved link, or mount target resolution needs their contents.
    #[builder(setter(into, strip_option), default)]
    pub resolve_broken_symlinks: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerFileOpts {
    /// Replace "${VAR}" or "$VAR" in the value of path according to the current environment variables defined in the container (e.g. "/$VAR/foo.txt").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithWorkdirOpts {
    /// Replace "${VAR}" or "$VAR" in the value of path according to the current environment variables defined in the container (e.g. "/$VAR/foo").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithEnvVariableOpts {
    /// Replace "${VAR}" or "$VAR" in the value according to the current environment variables defined in the container (e.g. "/opt/bin:$PATH").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithDockerHealthcheckOpts<'a> {
    /// Interval between running healthcheck. Example: "30s"
    #[builder(setter(into, strip_option), default)]
    pub interval: Option<&'a str>,
    /// The maximum number of consecutive failures before the container is marked as unhealthy. Example: "3"
    #[builder(setter(into, strip_option), default)]
    pub retries: Option<isize>,
    /// When true, command must be a single element, which is run using the container's shell
    #[builder(setter(into, strip_option), default)]
    pub shell: Option<bool>,
    /// StartInterval configures the duration between checks during the startup phase. Example: "5s"
    #[builder(setter(into, strip_option), default)]
    pub start_interval: Option<&'a str>,
    /// StartPeriod allows for failures during this initial startup period which do not count towards maximum number of retries. Example: "0s"
    #[builder(setter(into, strip_option), default)]
    pub start_period: Option<&'a str>,
    /// Healthcheck timeout. Example: "3s"
    #[builder(setter(into, strip_option), default)]
    pub timeout: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithEntrypointOpts {
    /// Don't reset the default arguments when setting the entrypoint. By default it is reset, since entrypoint and default args are often tightly coupled.
    #[builder(setter(into, strip_option), default)]
    pub keep_default_args: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithoutEntrypointOpts {
    /// Don't remove the default arguments when unsetting the entrypoint.
    #[builder(setter(into, strip_option), default)]
    pub keep_default_args: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithMountedDirectoryOpts<'a> {
    /// Replace "${VAR}" or "$VAR" in the value of path according to the current environment variables defined in the container (e.g. "/$VAR/foo").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
    /// Set the owner to the container's current user.
    #[builder(setter(into, strip_option), default)]
    pub inherit_owner: Option<bool>,
    /// A user:group to set for the mounted directory and its contents.
    /// The user and group can either be an ID (1000:1000) or a name (foo:bar).
    /// If the group is omitted, it defaults to the same as the user.
    #[builder(setter(into, strip_option), default)]
    pub owner: Option<&'a str>,
    /// Mount the directory read-only.
    #[builder(setter(into, strip_option), default)]
    pub read_only: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithMountedFileOpts<'a> {
    /// Replace "${VAR}" or "$VAR" in the value of path according to the current environment variables defined in the container (e.g. "/$VAR/foo.txt").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
    /// Set the owner to the container's current user.
    #[builder(setter(into, strip_option), default)]
    pub inherit_owner: Option<bool>,
    /// A user or user:group to set for the mounted file.
    /// The user and group can either be an ID (1000:1000) or a name (foo:bar).
    /// If the group is omitted, it defaults to the same as the user.
    #[builder(setter(into, strip_option), default)]
    pub owner: Option<&'a str>,
    /// Mount the file read-only.
    #[builder(setter(into, strip_option), default)]
    pub read_only: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithMountedFilesOpts {
    /// Replace "${VAR}" or "$VAR" in the value of path according to the current environment variables defined in the container (e.g. "/$VAR/lib").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithMountedTempOpts {
    /// Keep the temporary directory on the engine's disk instead of in memory, for contents too large for memory. Each process gets an empty directory of its own, removed once the process ends. It can't be combined with size.
    #[builder(setter(into, strip_option), default)]
    pub disk: Option<bool>,
    /// Replace "${VAR}" or "$VAR" in the value of path according to the current environment variables defined in the container (e.g. "/$VAR/foo").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
    /// Size of the temporary directory in bytes.
    #[builder(setter(into, strip_option), default)]
    pub size: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithMountedCacheOpts<'a> {
    /// Replace "${VAR}" or "$VAR" in the value of path according to the current environment variables defined in the container (e.g. "/$VAR/foo").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
    /// Set the owner to the container's current user.
    #[builder(setter(into, strip_option), default)]
    pub inherit_owner: Option<bool>,
    /// A user:group to set for the mounted cache directory.
    /// Note that this changes the ownership of the specified mount along with the initial filesystem provided by source (if any). It does not have any effect if/when the cache has already been created.
    /// The user and group can either be an ID (1000:1000) or a name (foo:bar).
    /// If the group is omitted, it defaults to the same as the user.
    #[builder(setter(into, strip_option), default)]
    pub owner: Option<&'a str>,
    /// Sharing mode of the cache volume.
    #[builder(setter(into, strip_option), default)]
    pub sharing: Option<CacheSharingMode>,
    /// Identifier of the directory to use as the cache volume's root.
    #[builder(setter(into, strip_option), default)]
    pub source: Option<Id>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithMountedVolumeOpts {
    /// Replace "${VAR}" or "$VAR" in the value of path according to the current environment variables defined in the container (e.g. "/$VAR/foo").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
    /// Mount the volume read-only.
    #[builder(setter(into, strip_option), default)]
    pub read_only: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithMountedSecretOpts<'a> {
    /// Replace "${VAR}" or "$VAR" in the value of path according to the current environment variables defined in the container (e.g. "/$VAR/foo").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
    /// Set the owner to the container's current user.
    #[builder(setter(into, strip_option), default)]
    pub inherit_owner: Option<bool>,
    /// Permission given to the mounted secret (e.g., 0600).
    /// This option requires an owner to be set to be active.
    #[builder(setter(into, strip_option), default)]
    pub mode: Option<isize>,
    /// A user:group to set for the mounted secret.
    /// The user and group can either be an ID (1000:1000) or a name (foo:bar).
    /// If the group is omitted, it defaults to the same as the user.
    #[builder(setter(into, strip_option), default)]
    pub owner: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithUnixSocketOpts<'a> {
    /// Replace "${VAR}" or "$VAR" in the value of path according to the current environment variables defined in the container (e.g. "/$VAR/foo").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
    /// Set the owner to the container's current user.
    #[builder(setter(into, strip_option), default)]
    pub inherit_owner: Option<bool>,
    /// A user:group to set for the mounted socket.
    /// The user and group can either be an ID (1000:1000) or a name (foo:bar).
    /// If the group is omitted, it defaults to the same as the user.
    #[builder(setter(into, strip_option), default)]
    pub owner: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithoutUnixSocketOpts {
    /// Replace "${VAR}" or "$VAR" in the value of path according to the current environment variables defined in the container (e.g. "/$VAR/foo").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithoutMountOpts {
    /// Replace "${VAR}" or "$VAR" in the value of path according to the current environment variables defined in the container (e.g. "/$VAR/foo").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithFileOpts<'a> {
    /// Replace "${VAR}" or "$VAR" in the value of path according to the current environment variables defined in the container (e.g. "/$VAR/foo.txt").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
    /// Set the owner to the container's current user.
    #[builder(setter(into, strip_option), default)]
    pub inherit_owner: Option<bool>,
    /// A user:group to set for the file.
    /// The user and group can either be an ID (1000:1000) or a name (foo:bar).
    /// If the group is omitted, it defaults to the same as the user.
    #[builder(setter(into, strip_option), default)]
    pub owner: Option<&'a str>,
    /// Permissions of the new file. Example: 0600
    #[builder(setter(into, strip_option), default)]
    pub permissions: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithoutFileOpts {
    /// Replace "${VAR}" or "$VAR" in the value of path according to the current environment variables defined in the container (e.g. "/$VAR/foo.txt").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithoutFilesOpts {
    /// Replace "${VAR}" or "$VAR" in the value of paths according to the current environment variables defined in the container (e.g. "/$VAR/foo.txt").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithFilesOpts<'a> {
    /// Replace "${VAR}" or "$VAR" in the value of path according to the current environment variables defined in the container (e.g. "/$VAR/foo.txt").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
    /// Set the owner to the container's current user.
    #[builder(setter(into, strip_option), default)]
    pub inherit_owner: Option<bool>,
    /// A user:group to set for the files.
    /// The user and group can either be an ID (1000:1000) or a name (foo:bar).
    /// If the group is omitted, it defaults to the same as the user.
    #[builder(setter(into, strip_option), default)]
    pub owner: Option<&'a str>,
    /// Permission given to the copied files (e.g., 0600).
    #[builder(setter(into, strip_option), default)]
    pub permissions: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithNewFileOpts<'a> {
    /// Replace "${VAR}" or "$VAR" in the value of path according to the current environment variables defined in the container (e.g. "/$VAR/foo.txt").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
    /// Set the owner to the container's current user.
    #[builder(setter(into, strip_option), default)]
    pub inherit_owner: Option<bool>,
    /// A user:group to set for the file.
    /// The user and group can either be an ID (1000:1000) or a name (foo:bar).
    /// If the group is omitted, it defaults to the same as the user.
    #[builder(setter(into, strip_option), default)]
    pub owner: Option<&'a str>,
    /// Permissions of the new file. Example: 0600
    #[builder(setter(into, strip_option), default)]
    pub permissions: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithDirectoryOpts<'a> {
    /// Patterns to exclude in the written directory (e.g. ["node_modules/**", ".gitignore", ".git/"]).
    #[builder(setter(into, strip_option), default)]
    pub exclude: Option<Vec<&'a str>>,
    /// Replace "${VAR}" or "$VAR" in the value of path according to the current environment variables defined in the container (e.g. "/$VAR/foo").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
    /// Apply .gitignore rules when writing the directory.
    #[builder(setter(into, strip_option), default)]
    pub gitignore: Option<bool>,
    /// Patterns to include in the written directory (e.g. ["*.go", "go.mod", "go.sum"]).
    #[builder(setter(into, strip_option), default)]
    pub include: Option<Vec<&'a str>>,
    /// Set the owner to the container's current user.
    #[builder(setter(into, strip_option), default)]
    pub inherit_owner: Option<bool>,
    /// A user:group to set for the directory and its contents.
    /// The user and group can either be an ID (1000:1000) or a name (foo:bar).
    /// If the group is omitted, it defaults to the same as the user.
    #[builder(setter(into, strip_option), default)]
    pub owner: Option<&'a str>,
    #[builder(setter(into, strip_option), default)]
    pub permissions: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithoutDirectoryOpts {
    /// Replace "${VAR}" or "$VAR" in the value of path according to the current environment variables defined in the container (e.g. "/$VAR/foo").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerExistsOpts {
    /// If specified, do not follow symlinks.
    #[builder(setter(into, strip_option), default)]
    pub do_not_follow_symlinks: Option<bool>,
    /// Replace "${VAR}" or "$VAR" in the value of path according to the current environment variables defined in the container (e.g. "/$VAR/foo").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
    /// If specified, also validate the type of file (e.g. "REGULAR_TYPE", "DIRECTORY_TYPE", or "SYMLINK_TYPE").
    #[builder(setter(into, strip_option), default)]
    pub expected_type: Option<ExistsType>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerStatOpts {
    /// If specified, do not follow symlinks.
    #[builder(setter(into, strip_option), default)]
    pub do_not_follow_symlinks: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithExecOpts<'a> {
    /// Connect Dagger clients started by the command to the current engine as new sessions, instead of as clients of the current session. Each connection gets its own session, released when that client closes.
    /// The command reaches the engine through DAGGER_ENGINE, so SDKs run a Dagger CLI: set _EXPERIMENTAL_DAGGER_CLI_BIN to one in the container, or let the SDK download one.
    /// Cannot be combined with "disableDaggerInDagger".
    #[builder(setter(into, strip_option), default)]
    pub dagger_in_dagger_new_session: Option<bool>,
    /// Disable Dagger API access for the executed command. By default, commands can connect to the current Dagger engine.
    #[builder(setter(into, strip_option), default)]
    pub disable_dagger_in_dagger: Option<bool>,
    /// Replace "${VAR}" or "$VAR" in the args according to the current environment variables defined in the container (e.g. "/$VAR/foo").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
    /// Exit codes this command is allowed to exit with without error
    #[builder(setter(into, strip_option), default)]
    pub expect: Option<ReturnType>,
    #[builder(setter(into, strip_option), default)]
    pub experimental_privileged_nesting: Option<bool>,
    /// Execute the command with all root capabilities. Like --privileged in Docker
    /// DANGER: this grants the command full access to the host system. Only use when 1) you trust the command being executed and 2) you specifically need this level of access.
    #[builder(setter(into, strip_option), default)]
    pub insecure_root_capabilities: Option<bool>,
    /// Skip the automatic init process injected into containers by default.
    /// Only use this if you specifically need the command to be pid 1 in the container. Otherwise it may result in unexpected behavior. If you're not sure, you don't need this.
    #[builder(setter(into, strip_option), default)]
    pub no_init: Option<bool>,
    /// Redirect the command's standard error to a file in the container. The redirected output is not logged. Example: "./stderr.txt"
    #[builder(setter(into, strip_option), default)]
    pub redirect_stderr: Option<&'a str>,
    /// Redirect the command's standard input from a file in the container. Example: "./stdin.txt"
    #[builder(setter(into, strip_option), default)]
    pub redirect_stdin: Option<&'a str>,
    /// Redirect the command's standard output to a file in the container. The redirected output is not logged. Example: "./stdout.txt"
    #[builder(setter(into, strip_option), default)]
    pub redirect_stdout: Option<&'a str>,
    /// Content to write to the command's standard input. Example: "Hello world")
    #[builder(setter(into, strip_option), default)]
    pub stdin: Option<&'a str>,
    /// Let the command, and the processes it starts, use the Linux kernel's transparent huge pages. Large-memory programs such as compilers can run faster with them, at some cost in memory.
    /// Without this, a command gets huge pages only for memory its own program asks huge pages for, as on a host set to "madvise". That only matters on hosts with Linux 6.18 or later whose transparent huge pages are set to "always" (/sys/kernel/mm/transparent_hugepage/enabled, or a size under /sys/kernel/mm/transparent_hugepage/hugepages-*). With the usual default settings, this changes nothing. On older kernels, commands get what the host's settings give them, whether they set this or not.
    /// It isn't part of the exec's cache key: an exec that differs from a cached one only in this setting reuses the cached result, whichever setting produced it.
    #[builder(setter(into, strip_option), default)]
    pub transparent_huge_pages: Option<bool>,
    /// Apply the OCI entrypoint, if present, by prepending it to the args. Ignored by default.
    #[builder(setter(into, strip_option), default)]
    pub use_entrypoint: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithSymlinkOpts {
    /// Replace "${VAR}" or "$VAR" in the value of path according to the current environment variables defined in the container (e.g. "/$VAR/foo.txt").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerPublishOpts {
    /// Force each layer of the published image to use the specified compression algorithm.
    /// If this is unset, then if a layer already has a compressed blob in the engine's cache, that will be used (this can result in a mix of compression algorithms for different layers). If this is unset and a layer has no compressed blob in the engine's cache, then it will be compressed using Gzip.
    #[builder(setter(into, strip_option), default)]
    pub forced_compression: Option<ImageLayerCompression>,
    /// Allow HTTPS registry communication without verifying the server certificate.
    #[builder(setter(into, strip_option), default)]
    pub insecure_skip_tls_verify: Option<bool>,
    /// Use the specified media types for the published image's layers.
    /// Defaults to "OCI", which is compatible with most recent registries, but "Docker" may be needed for older registries without OCI support.
    #[builder(setter(into, strip_option), default)]
    pub media_types: Option<ImageMediaTypes>,
    /// Identifiers for other platform specific containers.
    /// Used for multi-platform image.
    #[builder(setter(into, strip_option), default)]
    pub platform_variants: Option<Vec<Id>>,
    /// Protocol to use for registry communication.
    /// Defaults to "HTTPS". Use "HTTP" only for plain HTTP registries.
    #[builder(setter(into, strip_option), default)]
    pub protocol: Option<RegistryProtocol>,
    /// Use this provider exclusively for registry authentication during this operation.
    #[builder(setter(into, strip_option), default)]
    pub registry_auth_provider: Option<Id>,
    /// Service to use as the registry endpoint for the image address.
    /// The service will be started only for this push.
    #[builder(setter(into, strip_option), default)]
    pub registry_service: Option<Id>,
    /// Clamp the image's timestamps to this time, so that rebuilding unchanged files produces identical layers.
    /// Formatted in seconds following Unix epoch (e.g., 1672531199). File timestamps in every layer and the image's creation times that are later than this are set to it, as with BuildKit's rewrite-timestamp and SOURCE_DATE_EPOCH. Every layer is rewritten, so this costs time on each export.
    #[builder(setter(into, strip_option), default)]
    pub source_date_epoch: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerExportOpts {
    /// Replace "${VAR}" or "$VAR" in the value of path according to the current environment variables defined in the container (e.g. "/$VAR/foo").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
    /// Force each layer of the exported image to use the specified compression algorithm.
    /// If this is unset, then if a layer already has a compressed blob in the engine's cache, that will be used (this can result in a mix of compression algorithms for different layers). If this is unset and a layer has no compressed blob in the engine's cache, then it will be compressed using Gzip.
    #[builder(setter(into, strip_option), default)]
    pub forced_compression: Option<ImageLayerCompression>,
    /// Use the specified media types for the exported image's layers.
    /// Defaults to OCI, which is largely compatible with most recent container runtimes, but Docker may be needed for older runtimes without OCI support.
    #[builder(setter(into, strip_option), default)]
    pub media_types: Option<ImageMediaTypes>,
    /// Identifiers for other platform specific containers.
    /// Used for multi-platform image.
    #[builder(setter(into, strip_option), default)]
    pub platform_variants: Option<Vec<Id>>,
    /// Clamp the image's timestamps to this time, so that rebuilding unchanged files produces identical layers.
    /// Formatted in seconds following Unix epoch (e.g., 1672531199). File timestamps in every layer and the image's creation times that are later than this are set to it, as with BuildKit's rewrite-timestamp and SOURCE_DATE_EPOCH. Every layer is rewritten, so this costs time on each export.
    #[builder(setter(into, strip_option), default)]
    pub source_date_epoch: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerExportImageOpts {
    /// Force each layer of the exported image to use the specified compression algorithm.
    /// If this is unset, then if a layer already has a compressed blob in the engine's cache, that will be used (this can result in a mix of compression algorithms for different layers). If this is unset and a layer has no compressed blob in the engine's cache, then it will be compressed using Gzip.
    #[builder(setter(into, strip_option), default)]
    pub forced_compression: Option<ImageLayerCompression>,
    /// Use the specified media types for the exported image's layers.
    /// Defaults to OCI, which is largely compatible with most recent container runtimes, but Docker may be needed for older runtimes without OCI support.
    #[builder(setter(into, strip_option), default)]
    pub media_types: Option<ImageMediaTypes>,
    /// Identifiers for other platform specific containers.
    /// Used for multi-platform image.
    #[builder(setter(into, strip_option), default)]
    pub platform_variants: Option<Vec<Id>>,
    /// Clamp the image's timestamps to this time, so that rebuilding unchanged files produces identical layers.
    /// Formatted in seconds following Unix epoch (e.g., 1672531199). File timestamps in every layer and the image's creation times that are later than this are set to it, as with BuildKit's rewrite-timestamp and SOURCE_DATE_EPOCH. Every layer is rewritten, so this costs time on each export.
    #[builder(setter(into, strip_option), default)]
    pub source_date_epoch: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerAsTarballOpts {
    /// Force each layer of the image to use the specified compression algorithm.
    /// If this is unset, then if a layer already has a compressed blob in the engine's cache, that will be used (this can result in a mix of compression algorithms for different layers). If this is unset and a layer has no compressed blob in the engine's cache, then it will be compressed using Gzip.
    #[builder(setter(into, strip_option), default)]
    pub forced_compression: Option<ImageLayerCompression>,
    /// Use the specified media types for the image's layers.
    /// Defaults to OCI, which is largely compatible with most recent container runtimes, but Docker may be needed for older runtimes without OCI support.
    #[builder(setter(into, strip_option), default)]
    pub media_types: Option<ImageMediaTypes>,
    /// Identifiers for other platform specific containers.
    /// Used for multi-platform images.
    #[builder(setter(into, strip_option), default)]
    pub platform_variants: Option<Vec<Id>>,
    /// Clamp the image's timestamps to this time, so that rebuilding unchanged files produces identical layers.
    /// Formatted in seconds following Unix epoch (e.g., 1672531199). File timestamps in every layer and the image's creation times that are later than this are set to it, as with BuildKit's rewrite-timestamp and SOURCE_DATE_EPOCH. Every layer is rewritten, so this costs time on each export.
    #[builder(setter(into, strip_option), default)]
    pub source_date_epoch: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerImportOpts<'a> {
    /// Identifies the tag to import from the archive, if the archive bundles multiple tags.
    #[builder(setter(into, strip_option), default)]
    pub tag: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerManifestOpts {
    /// Force each layer of the image to use the specified compression algorithm.
    /// If this is unset, then if a layer already has a compressed blob in the engine's cache, that will be used (this can result in a mix of compression algorithms for different layers). If this is unset and a layer has no compressed blob in the engine's cache, then it will be compressed using Gzip.
    #[builder(setter(into, strip_option), default)]
    pub forced_compression: Option<ImageLayerCompression>,
    /// Media types to use for image layers. Defaults to OCI.
    #[builder(setter(into, strip_option), default)]
    pub media_types: Option<ImageMediaTypes>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerLayerOpts {
    /// Force each layer of the image to use the specified compression algorithm.
    /// If this is unset, then if a layer already has a compressed blob in the engine's cache, that will be used (this can result in a mix of compression algorithms for different layers). If this is unset and a layer has no compressed blob in the engine's cache, then it will be compressed using Gzip.
    #[builder(setter(into, strip_option), default)]
    pub forced_compression: Option<ImageLayerCompression>,
    /// Media types to use for image layers. Defaults to OCI.
    #[builder(setter(into, strip_option), default)]
    pub media_types: Option<ImageMediaTypes>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithExposedPortOpts<'a> {
    /// Port description. Example: "payment API endpoint"
    #[builder(setter(into, strip_option), default)]
    pub description: Option<&'a str>,
    /// Skip the health check when run as a service.
    #[builder(setter(into, strip_option), default)]
    pub experimental_skip_healthcheck: Option<bool>,
    /// The endpoint name when the container runs as a service. Defaults to the protocol and port number, for example "tcp-80".
    #[builder(setter(into, strip_option), default)]
    pub name: Option<&'a str>,
    /// Network protocol. Example: "tcp"
    #[builder(setter(into, strip_option), default)]
    pub protocol: Option<NetworkProtocol>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithoutExposedPortOpts {
    /// Port protocol to unexpose
    #[builder(setter(into, strip_option), default)]
    pub protocol: Option<NetworkProtocol>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithDefaultTerminalCmdOpts {
    /// Disable Dagger API access for the executed command. By default, commands can connect to the current Dagger engine.
    #[builder(setter(into, strip_option), default)]
    pub disable_dagger_in_dagger: Option<bool>,
    #[builder(setter(into, strip_option), default)]
    pub experimental_privileged_nesting: Option<bool>,
    /// Execute the command with all root capabilities. This is similar to running a command with "sudo" or executing "docker run" with the "--privileged" flag. Containerization does not provide any security guarantees when using this option. It should only be used when absolutely necessary and only with trusted commands.
    #[builder(setter(into, strip_option), default)]
    pub insecure_root_capabilities: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithShellOpts<'a> {
    /// Command arguments for batch use. The script is appended as one argument. Defaults to interactive followed by "-c".
    #[builder(setter(into, strip_option), default)]
    pub batch: Option<Vec<&'a str>>,
    /// Disable Dagger API access for the executed command. By default, commands can connect to the current Dagger engine.
    #[builder(setter(into, strip_option), default)]
    pub disable_dagger_in_dagger: Option<bool>,
    #[builder(setter(into, strip_option), default)]
    pub experimental_privileged_nesting: Option<bool>,
    /// Give the shell all root capabilities. Use only with trusted commands.
    #[builder(setter(into, strip_option), default)]
    pub insecure_root_capabilities: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerShellOpts {
    /// Return the batch command instead of the interactive command.
    #[builder(setter(into, strip_option), default)]
    pub batch: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithRunOpts<'a> {
    /// Override whether the shell is denied Dagger API access. Omit to use the configured shell setting.
    #[builder(setter(into, strip_option), default)]
    pub disable_dagger_in_dagger: Option<bool>,
    #[builder(setter(into, strip_option), default)]
    pub experimental_privileged_nesting: Option<bool>,
    /// Override whether the shell has all root capabilities.
    #[builder(setter(into, strip_option), default)]
    pub insecure_root_capabilities: Option<bool>,
    /// Override the batch shell arguments. Example: ["bash", "-c"].
    #[builder(setter(into, strip_option), default)]
    pub shell: Option<Vec<&'a str>>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerTerminalOpts<'a> {
    /// If set, override the container's default terminal command and invoke these command arguments instead.
    #[builder(setter(into, strip_option), default)]
    pub cmd: Option<Vec<&'a str>>,
    /// Disable Dagger API access for the executed command. By default, commands can connect to the current Dagger engine.
    #[builder(setter(into, strip_option), default)]
    pub disable_dagger_in_dagger: Option<bool>,
    #[builder(setter(into, strip_option), default)]
    pub experimental_privileged_nesting: Option<bool>,
    /// Execute the command with all root capabilities. This is similar to running a command with "sudo" or executing "docker run" with the "--privileged" flag. Containerization does not provide any security guarantees when using this option. It should only be used when absolutely necessary and only with trusted commands.
    #[builder(setter(into, strip_option), default)]
    pub insecure_root_capabilities: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerAsServiceOpts<'a> {
    /// Command to run instead of the container's default command (e.g., ["go", "run", "main.go"]).
    /// If empty, the container's default command is used.
    #[builder(setter(into, strip_option), default)]
    pub args: Option<Vec<&'a str>>,
    /// Connect Dagger clients started by the command to the current engine as new sessions, instead of as clients of the current session. Each connection gets its own session, released when that client closes.
    /// The command reaches the engine through DAGGER_ENGINE, so SDKs run a Dagger CLI: set _EXPERIMENTAL_DAGGER_CLI_BIN to one in the container, or let the SDK download one.
    /// Cannot be combined with "disableDaggerInDagger".
    #[builder(setter(into, strip_option), default)]
    pub dagger_in_dagger_new_session: Option<bool>,
    /// Disable Dagger API access for the executed command. By default, commands can connect to the current Dagger engine.
    #[builder(setter(into, strip_option), default)]
    pub disable_dagger_in_dagger: Option<bool>,
    /// Replace "${VAR}" or "$VAR" in the args according to the current environment variables defined in the container (e.g. "/$VAR/foo").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
    #[builder(setter(into, strip_option), default)]
    pub experimental_privileged_nesting: Option<bool>,
    /// Execute the command with all root capabilities. This is similar to running a command with "sudo" or executing "docker run" with the "--privileged" flag. Containerization does not provide any security guarantees when using this option. It should only be used when absolutely necessary and only with trusted commands.
    #[builder(setter(into, strip_option), default)]
    pub insecure_root_capabilities: Option<bool>,
    /// If set, skip the automatic init process injected into containers by default.
    /// This should only be used if the user requires that their exec process be the pid 1 process in the container. Otherwise it may result in unexpected behavior.
    #[builder(setter(into, strip_option), default)]
    pub no_init: Option<bool>,
    /// If the container has an entrypoint, prepend it to the args.
    #[builder(setter(into, strip_option), default)]
    pub use_entrypoint: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerAsStdioServerOpts<'a> {
    /// Command to run instead of the container's default command (e.g., ["node", "mcp-server.js"]).
    /// If empty, the container's default command is used.
    #[builder(setter(into, strip_option), default)]
    pub args: Option<Vec<&'a str>>,
    /// Connect Dagger clients started by the command to the current engine as new sessions, instead of as clients of the current session. Each connection gets its own session, released when that client closes.
    /// The command reaches the engine through DAGGER_ENGINE, so SDKs run a Dagger CLI: set _EXPERIMENTAL_DAGGER_CLI_BIN to one in the container, or let the SDK download one.
    /// Cannot be combined with "disableDaggerInDagger".
    #[builder(setter(into, strip_option), default)]
    pub dagger_in_dagger_new_session: Option<bool>,
    /// Disable Dagger API access for the executed command. By default, commands can connect to the current Dagger engine.
    #[builder(setter(into, strip_option), default)]
    pub disable_dagger_in_dagger: Option<bool>,
    /// Replace "${VAR}" or "$VAR" in the args according to the current environment variables defined in the container (e.g. "/$VAR/foo").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
    /// Execute the command with all root capabilities. This is similar to running a command with "sudo" or executing "docker run" with the "--privileged" flag. Containerization does not provide any security guarantees when using this option. It should only be used when absolutely necessary and only with trusted commands.
    #[builder(setter(into, strip_option), default)]
    pub insecure_root_capabilities: Option<bool>,
    /// If set, skip the automatic init process injected into containers by default.
    #[builder(setter(into, strip_option), default)]
    pub no_init: Option<bool>,
    /// If the container has an entrypoint, prepend it to the args.
    #[builder(setter(into, strip_option), default)]
    pub use_entrypoint: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerUpOpts<'a> {
    /// Listen on all host interfaces (0.0.0.0). Other machines can then connect to the forwarded ports.
    #[builder(setter(into, strip_option), default)]
    pub all_interfaces: Option<bool>,
    /// Command to run instead of the container's default command (e.g., ["go", "run", "main.go"]).
    /// If empty, the container's default command is used.
    #[builder(setter(into, strip_option), default)]
    pub args: Option<Vec<&'a str>>,
    /// Connect Dagger clients started by the command to the current engine as new sessions, instead of as clients of the current session. Each connection gets its own session, released when that client closes.
    /// The command reaches the engine through DAGGER_ENGINE, so SDKs run a Dagger CLI: set _EXPERIMENTAL_DAGGER_CLI_BIN to one in the container, or let the SDK download one.
    /// Cannot be combined with "disableDaggerInDagger".
    #[builder(setter(into, strip_option), default)]
    pub dagger_in_dagger_new_session: Option<bool>,
    /// Disable Dagger API access for the executed command. By default, commands can connect to the current Dagger engine.
    #[builder(setter(into, strip_option), default)]
    pub disable_dagger_in_dagger: Option<bool>,
    /// Replace "${VAR}" or "$VAR" in the args according to the current environment variables defined in the container (e.g. "/$VAR/foo").
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
    #[builder(setter(into, strip_option), default)]
    pub experimental_privileged_nesting: Option<bool>,
    /// Execute the command with all root capabilities. This is similar to running a command with "sudo" or executing "docker run" with the "--privileged" flag. Containerization does not provide any security guarantees when using this option. It should only be used when absolutely necessary and only with trusted commands.
    #[builder(setter(into, strip_option), default)]
    pub insecure_root_capabilities: Option<bool>,
    /// If set, skip the automatic init process injected into containers by default.
    /// This should only be used if the user requires that their exec process be the pid 1 process in the container. Otherwise it may result in unexpected behavior.
    #[builder(setter(into, strip_option), default)]
    pub no_init: Option<bool>,
    /// List of frontend/backend port mappings to forward.
    /// Frontend is the port accepting traffic on the host, backend is the service port.
    #[builder(setter(into, strip_option), default)]
    pub ports: Option<Vec<PortForward>>,
    /// Bind each tunnel port to a random port on the host.
    #[builder(setter(into, strip_option), default)]
    pub random: Option<bool>,
    /// If the container has an entrypoint, prepend it to the args.
    #[builder(setter(into, strip_option), default)]
    pub use_entrypoint: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ContainerWithServiceEndpointVariableOpts<'a> {
    /// The URL scheme. Default: the appProtocol of the endpoint. With no scheme, the value is "host:port".
    #[builder(setter(into, strip_option), default)]
    pub scheme: Option<&'a str>,
}
impl IntoID<Id> for Container {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Container {
    fn graphql_type() -> &'static str {
        "Container"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Container {
    /// A unique identifier for this Container.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Forces evaluation of the pipeline in the engine.
    /// It doesn't run the default command if no exec has been set.
    pub async fn sync(&self) -> Result<Container, DaggerError> {
        let query = self.selection.select("sync");
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(Container {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Container"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// Download a container image, and apply it to the container state. All previous state will be lost.
    ///
    /// # Arguments
    ///
    /// * `address` - Address of the container image to download, in standard OCI ref format. Example: "registry.dagger.io/engine:latest".
    ///
    /// An address without a tag or digest selects the greatest stable release tag, falling back to the literal "latest" tag when no eligible release exists.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn from(&self, address: impl Into<String>) -> Container {
        let mut query = self.selection.select("from");
        query = query.arg("address", address.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Download a container image, and apply it to the container state. All previous state will be lost.
    ///
    /// # Arguments
    ///
    /// * `address` - Address of the container image to download, in standard OCI ref format. Example: "registry.dagger.io/engine:latest".
    ///
    /// An address without a tag or digest selects the greatest stable release tag, falling back to the literal "latest" tag when no eligible release exists.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn from_opts<'a>(
        &self,
        address: impl Into<String>,
        opts: ContainerFromOpts<'a>,
    ) -> Container {
        let mut query = self.selection.select("from");
        query = query.arg("address", address.into());
        if let Some(version) = opts.version {
            query = query.arg("version", version);
        }
        if let Some(registry_service) = opts.registry_service {
            query = query.arg("registryService", registry_service);
        }
        if let Some(protocol) = opts.protocol {
            query = query.arg("protocol", protocol);
        }
        if let Some(insecure_skip_tls_verify) = opts.insecure_skip_tls_verify {
            query = query.arg("insecureSkipTlsVerify", insecure_skip_tls_verify);
        }
        if let Some(no_lock) = opts.no_lock {
            query = query.arg("noLock", no_lock);
        }
        if let Some(registry_auth_provider) = opts.registry_auth_provider {
            query = query.arg("registryAuthProvider", registry_auth_provider);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a snapshot of the container's root filesystem. The snapshot can be modified then written back using withRootfs. Use that method for filesystem modifications.
    pub fn rootfs(&self) -> Directory {
        let query = self.selection.select("rootfs");
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Change the container's root filesystem. The previous root filesystem will be lost.
    ///
    /// # Arguments
    ///
    /// * `directory` - The new root filesystem.
    pub fn with_rootfs(&self, directory: impl IntoID<Id>) -> Container {
        let mut query = self.selection.select("withRootfs");
        query = query.arg_lazy(
            "directory",
            Box::new(move || {
                let directory = directory.clone();
                Box::pin(async move { directory.into_id().await.unwrap().quote() })
            }),
        );
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieve a directory from the container's root filesystem
    /// Mounts are included.
    ///
    /// # Arguments
    ///
    /// * `path` - The path of the directory to retrieve (e.g., "./src").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn directory(&self, path: impl Into<String>) -> Directory {
        let mut query = self.selection.select("directory");
        query = query.arg("path", path.into());
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieve a directory from the container's root filesystem
    /// Mounts are included.
    ///
    /// # Arguments
    ///
    /// * `path` - The path of the directory to retrieve (e.g., "./src").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn directory_opts(
        &self,
        path: impl Into<String>,
        opts: ContainerDirectoryOpts,
    ) -> Directory {
        let mut query = self.selection.select("directory");
        query = query.arg("path", path.into());
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        if let Some(resolve_broken_symlinks) = opts.resolve_broken_symlinks {
            query = query.arg("resolveBrokenSymlinks", resolve_broken_symlinks);
        }
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves a file at the given path.
    /// Mounts are included.
    ///
    /// # Arguments
    ///
    /// * `path` - The path of the file to retrieve (e.g., "./README.md").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn file(&self, path: impl Into<String>) -> File {
        let mut query = self.selection.select("file");
        query = query.arg("path", path.into());
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves a file at the given path.
    /// Mounts are included.
    ///
    /// # Arguments
    ///
    /// * `path` - The path of the file to retrieve (e.g., "./README.md").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn file_opts(&self, path: impl Into<String>, opts: ContainerFileOpts) -> File {
        let mut query = self.selection.select("file");
        query = query.arg("path", path.into());
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves the user to be set for all commands.
    pub async fn user(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("user");
        query.execute(self.graphql_client.clone()).await
    }
    /// Retrieves this container with a different command user.
    ///
    /// # Arguments
    ///
    /// * `name` - The user to set (e.g., "root").
    pub fn with_user(&self, name: impl Into<String>) -> Container {
        let mut query = self.selection.select("withUser");
        query = query.arg("name", name.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container with an unset command user.
    /// Should default to root.
    pub fn without_user(&self) -> Container {
        let query = self.selection.select("withoutUser");
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves the working directory for all commands.
    pub async fn workdir(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("workdir");
        query.execute(self.graphql_client.clone()).await
    }
    /// Change the container's working directory. Like WORKDIR in Dockerfile.
    ///
    /// # Arguments
    ///
    /// * `path` - The path to set as the working directory (e.g., "/app").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_workdir(&self, path: impl Into<String>) -> Container {
        let mut query = self.selection.select("withWorkdir");
        query = query.arg("path", path.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Change the container's working directory. Like WORKDIR in Dockerfile.
    ///
    /// # Arguments
    ///
    /// * `path` - The path to set as the working directory (e.g., "/app").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_workdir_opts(
        &self,
        path: impl Into<String>,
        opts: ContainerWithWorkdirOpts,
    ) -> Container {
        let mut query = self.selection.select("withWorkdir");
        query = query.arg("path", path.into());
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Unset the container's working directory.
    /// Should default to "/".
    pub fn without_workdir(&self) -> Container {
        let query = self.selection.select("withoutWorkdir");
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves the list of persistent environment variables configured on the container.
    pub async fn env_variables(&self) -> Result<Vec<EnvVariable>, DaggerError> {
        let query = self.selection.select("envVariables");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| EnvVariable {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("EnvVariable"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Retrieves the value of the specified persistent environment variable.
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the environment variable to retrieve (e.g., "PATH").
    pub async fn env_variable(&self, name: impl Into<String>) -> Result<String, DaggerError> {
        let mut query = self.selection.select("envVariable");
        query = query.arg("name", name.into());
        query.execute(self.graphql_client.clone()).await
    }
    /// Set a new environment variable in the container.
    ///
    /// # Arguments
    ///
    /// * `name` - Name of the environment variable (e.g., "HOST").
    /// * `value` - Value of the environment variable. (e.g., "localhost").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_env_variable(
        &self,
        name: impl Into<String>,
        value: impl Into<String>,
    ) -> Container {
        let mut query = self.selection.select("withEnvVariable");
        query = query.arg("name", name.into());
        query = query.arg("value", value.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Set a new environment variable in the container.
    ///
    /// # Arguments
    ///
    /// * `name` - Name of the environment variable (e.g., "HOST").
    /// * `value` - Value of the environment variable. (e.g., "localhost").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_env_variable_opts(
        &self,
        name: impl Into<String>,
        value: impl Into<String>,
        opts: ContainerWithEnvVariableOpts,
    ) -> Container {
        let mut query = self.selection.select("withEnvVariable");
        query = query.arg("name", name.into());
        query = query.arg("value", value.into());
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Export environment variables from an env-file to the container.
    ///
    /// # Arguments
    ///
    /// * `source` - Identifier of the envfile
    pub fn with_env_file_variables(&self, source: impl IntoID<Id>) -> Container {
        let mut query = self.selection.select("withEnvFileVariables");
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Set a new environment variable, using a secret value
    ///
    /// # Arguments
    ///
    /// * `name` - Name of the secret variable (e.g., "API_SECRET").
    /// * `secret` - Identifier of the secret value.
    pub fn with_secret_variable(
        &self,
        name: impl Into<String>,
        secret: impl IntoID<Id>,
    ) -> Container {
        let mut query = self.selection.select("withSecretVariable");
        query = query.arg("name", name.into());
        query = query.arg_lazy(
            "secret",
            Box::new(move || {
                let secret = secret.clone();
                Box::pin(async move { secret.into_id().await.unwrap().quote() })
            }),
        );
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Set a new non-secret environment variable for future execs without invalidating exec cache when only its value changes.
    /// This is an expert-only escape hatch. If a volatile value affects observable exec results, stale cached results may be reused.
    ///
    /// # Arguments
    ///
    /// * `name` - Name of the volatile variable (e.g., "CI_RUN_ID").
    /// * `value` - Value of the volatile variable.
    pub fn with_volatile_variable(
        &self,
        name: impl Into<String>,
        value: impl Into<String>,
    ) -> Container {
        let mut query = self.selection.select("withVolatileVariable");
        query = query.arg("name", name.into());
        query = query.arg("value", value.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container minus the given environment variable.
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the environment variable (e.g., "HOST").
    pub fn without_env_variable(&self, name: impl Into<String>) -> Container {
        let mut query = self.selection.select("withoutEnvVariable");
        query = query.arg("name", name.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container minus the given environment variable containing the secret.
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the environment variable (e.g., "HOST").
    pub fn without_secret_variable(&self, name: impl Into<String>) -> Container {
        let mut query = self.selection.select("withoutSecretVariable");
        query = query.arg("name", name.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container minus the given volatile environment variable.
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the volatile environment variable (e.g., "CI_RUN_ID").
    pub fn without_volatile_variable(&self, name: impl Into<String>) -> Container {
        let mut query = self.selection.select("withoutVolatileVariable");
        query = query.arg("name", name.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container plus the given label.
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the label (e.g., "org.opencontainers.artifact.created").
    /// * `value` - The value of the label (e.g., "2023-01-01T00:00:00Z").
    pub fn with_label(&self, name: impl Into<String>, value: impl Into<String>) -> Container {
        let mut query = self.selection.select("withLabel");
        query = query.arg("name", name.into());
        query = query.arg("value", value.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves the value of the specified label.
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the label (e.g., "org.opencontainers.artifact.created").
    pub async fn label(&self, name: impl Into<String>) -> Result<String, DaggerError> {
        let mut query = self.selection.select("label");
        query = query.arg("name", name.into());
        query.execute(self.graphql_client.clone()).await
    }
    /// Retrieves the list of labels passed to container.
    pub async fn labels(&self) -> Result<Vec<Label>, DaggerError> {
        let query = self.selection.select("labels");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| Label {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("Label"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Retrieves this container minus the given environment label.
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the label to remove (e.g., "org.opencontainers.artifact.created").
    pub fn without_label(&self, name: impl Into<String>) -> Container {
        let mut query = self.selection.select("withoutLabel");
        query = query.arg("name", name.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container with the specificed docker healtcheck command set.
    ///
    /// # Arguments
    ///
    /// * `args` - Healthcheck command to execute. Example: ["go", "run", "main.go"].
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_docker_healthcheck(&self, args: Vec<impl Into<String>>) -> Container {
        let mut query = self.selection.select("withDockerHealthcheck");
        query = query.arg(
            "args",
            args.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container with the specificed docker healtcheck command set.
    ///
    /// # Arguments
    ///
    /// * `args` - Healthcheck command to execute. Example: ["go", "run", "main.go"].
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_docker_healthcheck_opts<'a>(
        &self,
        args: Vec<impl Into<String>>,
        opts: ContainerWithDockerHealthcheckOpts<'a>,
    ) -> Container {
        let mut query = self.selection.select("withDockerHealthcheck");
        query = query.arg(
            "args",
            args.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        if let Some(shell) = opts.shell {
            query = query.arg("shell", shell);
        }
        if let Some(interval) = opts.interval {
            query = query.arg("interval", interval);
        }
        if let Some(timeout) = opts.timeout {
            query = query.arg("timeout", timeout);
        }
        if let Some(start_period) = opts.start_period {
            query = query.arg("startPeriod", start_period);
        }
        if let Some(start_interval) = opts.start_interval {
            query = query.arg("startInterval", start_interval);
        }
        if let Some(retries) = opts.retries {
            query = query.arg("retries", retries);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container without a configured docker healtcheck command.
    pub fn without_docker_healthcheck(&self) -> Container {
        let query = self.selection.select("withoutDockerHealthcheck");
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container's configured docker healthcheck.
    pub async fn docker_healthcheck(&self) -> Result<Option<HealthcheckConfig>, DaggerError> {
        let query = self.selection.select("dockerHealthcheck");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| HealthcheckConfig {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("HealthcheckConfig"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// Return the container's OCI entrypoint.
    pub async fn entrypoint(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("entrypoint");
        query.execute(self.graphql_client.clone()).await
    }
    /// Set an OCI-style entrypoint. It will be included in the container's OCI configuration. Note, withExec ignores the entrypoint by default.
    ///
    /// # Arguments
    ///
    /// * `args` - Arguments of the entrypoint. Example: ["go", "run"].
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_entrypoint(&self, args: Vec<impl Into<String>>) -> Container {
        let mut query = self.selection.select("withEntrypoint");
        query = query.arg(
            "args",
            args.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Set an OCI-style entrypoint. It will be included in the container's OCI configuration. Note, withExec ignores the entrypoint by default.
    ///
    /// # Arguments
    ///
    /// * `args` - Arguments of the entrypoint. Example: ["go", "run"].
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_entrypoint_opts(
        &self,
        args: Vec<impl Into<String>>,
        opts: ContainerWithEntrypointOpts,
    ) -> Container {
        let mut query = self.selection.select("withEntrypoint");
        query = query.arg(
            "args",
            args.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        if let Some(keep_default_args) = opts.keep_default_args {
            query = query.arg("keepDefaultArgs", keep_default_args);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Reset the container's OCI entrypoint.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn without_entrypoint(&self) -> Container {
        let query = self.selection.select("withoutEntrypoint");
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Reset the container's OCI entrypoint.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn without_entrypoint_opts(&self, opts: ContainerWithoutEntrypointOpts) -> Container {
        let mut query = self.selection.select("withoutEntrypoint");
        if let Some(keep_default_args) = opts.keep_default_args {
            query = query.arg("keepDefaultArgs", keep_default_args);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return the container's default arguments.
    pub async fn default_args(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("defaultArgs");
        query.execute(self.graphql_client.clone()).await
    }
    /// Configures default arguments for future commands. Like CMD in Dockerfile.
    ///
    /// # Arguments
    ///
    /// * `args` - Arguments to prepend to future executions (e.g., ["-v", "--no-cache"]).
    pub fn with_default_args(&self, args: Vec<impl Into<String>>) -> Container {
        let mut query = self.selection.select("withDefaultArgs");
        query = query.arg(
            "args",
            args.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Remove the container's default arguments.
    pub fn without_default_args(&self) -> Container {
        let query = self.selection.select("withoutDefaultArgs");
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves the list of paths where a directory is mounted.
    pub async fn mounts(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("mounts");
        query.execute(self.graphql_client.clone()).await
    }
    /// Retrieves this container plus a directory mounted at the given path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the mounted directory (e.g., "/mnt/directory").
    /// * `source` - Identifier of the mounted directory.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_mounted_directory(
        &self,
        path: impl Into<String>,
        source: impl IntoID<Id>,
    ) -> Container {
        let mut query = self.selection.select("withMountedDirectory");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container plus a directory mounted at the given path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the mounted directory (e.g., "/mnt/directory").
    /// * `source` - Identifier of the mounted directory.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_mounted_directory_opts<'a>(
        &self,
        path: impl Into<String>,
        source: impl IntoID<Id>,
        opts: ContainerWithMountedDirectoryOpts<'a>,
    ) -> Container {
        let mut query = self.selection.select("withMountedDirectory");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(owner) = opts.owner {
            query = query.arg("owner", owner);
        }
        if let Some(inherit_owner) = opts.inherit_owner {
            query = query.arg("inheritOwner", inherit_owner);
        }
        if let Some(read_only) = opts.read_only {
            query = query.arg("readOnly", read_only);
        }
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container plus a file mounted at the given path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the mounted file (e.g., "/tmp/file.txt").
    /// * `source` - Identifier of the mounted file.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_mounted_file(&self, path: impl Into<String>, source: impl IntoID<Id>) -> Container {
        let mut query = self.selection.select("withMountedFile");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container plus a file mounted at the given path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the mounted file (e.g., "/tmp/file.txt").
    /// * `source` - Identifier of the mounted file.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_mounted_file_opts<'a>(
        &self,
        path: impl Into<String>,
        source: impl IntoID<Id>,
        opts: ContainerWithMountedFileOpts<'a>,
    ) -> Container {
        let mut query = self.selection.select("withMountedFile");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(owner) = opts.owner {
            query = query.arg("owner", owner);
        }
        if let Some(inherit_owner) = opts.inherit_owner {
            query = query.arg("inheritOwner", inherit_owner);
        }
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        if let Some(read_only) = opts.read_only {
            query = query.arg("readOnly", read_only);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container plus the given files mounted read-only in a directory at the given path.
    /// Each file appears under the base name of its path. The directory holds nothing else, and nothing can be written to it.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the directory holding the files (e.g., "/work/lib").
    /// * `sources` - Identifiers of the files to mount. Two files with the same base name are an error.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_mounted_files(&self, path: impl Into<String>, sources: Vec<Id>) -> Container {
        let mut query = self.selection.select("withMountedFiles");
        query = query.arg("path", path.into());
        query = query.arg("sources", sources);
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container plus the given files mounted read-only in a directory at the given path.
    /// Each file appears under the base name of its path. The directory holds nothing else, and nothing can be written to it.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the directory holding the files (e.g., "/work/lib").
    /// * `sources` - Identifiers of the files to mount. Two files with the same base name are an error.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_mounted_files_opts(
        &self,
        path: impl Into<String>,
        sources: Vec<Id>,
        opts: ContainerWithMountedFilesOpts,
    ) -> Container {
        let mut query = self.selection.select("withMountedFiles");
        query = query.arg("path", path.into());
        query = query.arg("sources", sources);
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container plus a temporary directory mounted at the given path. Any writes will be ephemeral to a single withExec call; they will not be persisted to subsequent withExecs.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the temporary directory (e.g., "/tmp/temp_dir").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_mounted_temp(&self, path: impl Into<String>) -> Container {
        let mut query = self.selection.select("withMountedTemp");
        query = query.arg("path", path.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container plus a temporary directory mounted at the given path. Any writes will be ephemeral to a single withExec call; they will not be persisted to subsequent withExecs.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the temporary directory (e.g., "/tmp/temp_dir").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_mounted_temp_opts(
        &self,
        path: impl Into<String>,
        opts: ContainerWithMountedTempOpts,
    ) -> Container {
        let mut query = self.selection.select("withMountedTemp");
        query = query.arg("path", path.into());
        if let Some(size) = opts.size {
            query = query.arg("size", size);
        }
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        if let Some(disk) = opts.disk {
            query = query.arg("disk", disk);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container plus a cache volume mounted at the given path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the cache directory (e.g., "/root/.npm").
    /// * `cache` - Identifier of the cache volume to mount.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_mounted_cache(&self, path: impl Into<String>, cache: impl IntoID<Id>) -> Container {
        let mut query = self.selection.select("withMountedCache");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "cache",
            Box::new(move || {
                let cache = cache.clone();
                Box::pin(async move { cache.into_id().await.unwrap().quote() })
            }),
        );
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container plus a cache volume mounted at the given path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the cache directory (e.g., "/root/.npm").
    /// * `cache` - Identifier of the cache volume to mount.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_mounted_cache_opts<'a>(
        &self,
        path: impl Into<String>,
        cache: impl IntoID<Id>,
        opts: ContainerWithMountedCacheOpts<'a>,
    ) -> Container {
        let mut query = self.selection.select("withMountedCache");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "cache",
            Box::new(move || {
                let cache = cache.clone();
                Box::pin(async move { cache.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(source) = opts.source {
            query = query.arg("source", source);
        }
        if let Some(sharing) = opts.sharing {
            query = query.arg("sharing", sharing);
        }
        if let Some(owner) = opts.owner {
            query = query.arg("owner", owner);
        }
        if let Some(inherit_owner) = opts.inherit_owner {
            query = query.arg("inheritOwner", inherit_owner);
        }
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container plus a volume mounted at the given path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the volume mount (e.g., "/mnt/volume").
    /// * `volume` - Identifier of the volume to mount.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_mounted_volume(
        &self,
        path: impl Into<String>,
        volume: impl IntoID<Id>,
    ) -> Container {
        let mut query = self.selection.select("withMountedVolume");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "volume",
            Box::new(move || {
                let volume = volume.clone();
                Box::pin(async move { volume.into_id().await.unwrap().quote() })
            }),
        );
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container plus a volume mounted at the given path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the volume mount (e.g., "/mnt/volume").
    /// * `volume` - Identifier of the volume to mount.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_mounted_volume_opts(
        &self,
        path: impl Into<String>,
        volume: impl IntoID<Id>,
        opts: ContainerWithMountedVolumeOpts,
    ) -> Container {
        let mut query = self.selection.select("withMountedVolume");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "volume",
            Box::new(move || {
                let volume = volume.clone();
                Box::pin(async move { volume.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(read_only) = opts.read_only {
            query = query.arg("readOnly", read_only);
        }
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container plus a secret mounted into a file at the given path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the secret file (e.g., "/tmp/secret.txt").
    /// * `source` - Identifier of the secret to mount.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_mounted_secret(
        &self,
        path: impl Into<String>,
        source: impl IntoID<Id>,
    ) -> Container {
        let mut query = self.selection.select("withMountedSecret");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container plus a secret mounted into a file at the given path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the secret file (e.g., "/tmp/secret.txt").
    /// * `source` - Identifier of the secret to mount.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_mounted_secret_opts<'a>(
        &self,
        path: impl Into<String>,
        source: impl IntoID<Id>,
        opts: ContainerWithMountedSecretOpts<'a>,
    ) -> Container {
        let mut query = self.selection.select("withMountedSecret");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(owner) = opts.owner {
            query = query.arg("owner", owner);
        }
        if let Some(inherit_owner) = opts.inherit_owner {
            query = query.arg("inheritOwner", inherit_owner);
        }
        if let Some(mode) = opts.mode {
            query = query.arg("mode", mode);
        }
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container plus a socket forwarded to the given Unix socket path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the forwarded Unix socket (e.g., "/tmp/socket").
    /// * `source` - Identifier of the socket to forward.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_unix_socket(&self, path: impl Into<String>, source: impl IntoID<Id>) -> Container {
        let mut query = self.selection.select("withUnixSocket");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container plus a socket forwarded to the given Unix socket path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the forwarded Unix socket (e.g., "/tmp/socket").
    /// * `source` - Identifier of the socket to forward.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_unix_socket_opts<'a>(
        &self,
        path: impl Into<String>,
        source: impl IntoID<Id>,
        opts: ContainerWithUnixSocketOpts<'a>,
    ) -> Container {
        let mut query = self.selection.select("withUnixSocket");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(owner) = opts.owner {
            query = query.arg("owner", owner);
        }
        if let Some(inherit_owner) = opts.inherit_owner {
            query = query.arg("inheritOwner", inherit_owner);
        }
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container with a previously added Unix socket removed.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the socket to remove (e.g., "/tmp/socket").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn without_unix_socket(&self, path: impl Into<String>) -> Container {
        let mut query = self.selection.select("withoutUnixSocket");
        query = query.arg("path", path.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container with a previously added Unix socket removed.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the socket to remove (e.g., "/tmp/socket").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn without_unix_socket_opts(
        &self,
        path: impl Into<String>,
        opts: ContainerWithoutUnixSocketOpts,
    ) -> Container {
        let mut query = self.selection.select("withoutUnixSocket");
        query = query.arg("path", path.into());
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container after unmounting everything at the given path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the cache directory (e.g., "/root/.npm").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn without_mount(&self, path: impl Into<String>) -> Container {
        let mut query = self.selection.select("withoutMount");
        query = query.arg("path", path.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container after unmounting everything at the given path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the cache directory (e.g., "/root/.npm").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn without_mount_opts(
        &self,
        path: impl Into<String>,
        opts: ContainerWithoutMountOpts,
    ) -> Container {
        let mut query = self.selection.select("withoutMount");
        query = query.arg("path", path.into());
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a container snapshot with a file added
    ///
    /// # Arguments
    ///
    /// * `path` - Path of the new file. Example: "/path/to/new-file.txt"
    /// * `source` - File to add
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_file(&self, path: impl Into<String>, source: impl IntoID<Id>) -> Container {
        let mut query = self.selection.select("withFile");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a container snapshot with a file added
    ///
    /// # Arguments
    ///
    /// * `path` - Path of the new file. Example: "/path/to/new-file.txt"
    /// * `source` - File to add
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_file_opts<'a>(
        &self,
        path: impl Into<String>,
        source: impl IntoID<Id>,
        opts: ContainerWithFileOpts<'a>,
    ) -> Container {
        let mut query = self.selection.select("withFile");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(permissions) = opts.permissions {
            query = query.arg("permissions", permissions);
        }
        if let Some(owner) = opts.owner {
            query = query.arg("owner", owner);
        }
        if let Some(inherit_owner) = opts.inherit_owner {
            query = query.arg("inheritOwner", inherit_owner);
        }
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container with the file at the given path removed.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the file to remove (e.g., "/file.txt").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn without_file(&self, path: impl Into<String>) -> Container {
        let mut query = self.selection.select("withoutFile");
        query = query.arg("path", path.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container with the file at the given path removed.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the file to remove (e.g., "/file.txt").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn without_file_opts(
        &self,
        path: impl Into<String>,
        opts: ContainerWithoutFileOpts,
    ) -> Container {
        let mut query = self.selection.select("withoutFile");
        query = query.arg("path", path.into());
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a new container spanshot with specified files removed
    ///
    /// # Arguments
    ///
    /// * `paths` - Paths of the files to remove. Example: ["foo.txt, "/root/.ssh/config"
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn without_files(&self, paths: Vec<impl Into<String>>) -> Container {
        let mut query = self.selection.select("withoutFiles");
        query = query.arg(
            "paths",
            paths.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a new container spanshot with specified files removed
    ///
    /// # Arguments
    ///
    /// * `paths` - Paths of the files to remove. Example: ["foo.txt, "/root/.ssh/config"
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn without_files_opts(
        &self,
        paths: Vec<impl Into<String>>,
        opts: ContainerWithoutFilesOpts,
    ) -> Container {
        let mut query = self.selection.select("withoutFiles");
        query = query.arg(
            "paths",
            paths.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container plus the contents of the given files copied to the given path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location where copied files should be placed (e.g., "/src").
    /// * `sources` - Identifiers of the files to copy.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_files(&self, path: impl Into<String>, sources: Vec<Id>) -> Container {
        let mut query = self.selection.select("withFiles");
        query = query.arg("path", path.into());
        query = query.arg("sources", sources);
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container plus the contents of the given files copied to the given path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location where copied files should be placed (e.g., "/src").
    /// * `sources` - Identifiers of the files to copy.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_files_opts<'a>(
        &self,
        path: impl Into<String>,
        sources: Vec<Id>,
        opts: ContainerWithFilesOpts<'a>,
    ) -> Container {
        let mut query = self.selection.select("withFiles");
        query = query.arg("path", path.into());
        query = query.arg("sources", sources);
        if let Some(permissions) = opts.permissions {
            query = query.arg("permissions", permissions);
        }
        if let Some(owner) = opts.owner {
            query = query.arg("owner", owner);
        }
        if let Some(inherit_owner) = opts.inherit_owner {
            query = query.arg("inheritOwner", inherit_owner);
        }
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a new container snapshot, with a file added to its filesystem with text content
    ///
    /// # Arguments
    ///
    /// * `path` - Path of the new file. May be relative or absolute. Example: "README.md" or "/etc/profile"
    /// * `contents` - Contents of the new file. Example: "Hello world!"
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_new_file(&self, path: impl Into<String>, contents: impl Into<String>) -> Container {
        let mut query = self.selection.select("withNewFile");
        query = query.arg("path", path.into());
        query = query.arg("contents", contents.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a new container snapshot, with a file added to its filesystem with text content
    ///
    /// # Arguments
    ///
    /// * `path` - Path of the new file. May be relative or absolute. Example: "README.md" or "/etc/profile"
    /// * `contents` - Contents of the new file. Example: "Hello world!"
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_new_file_opts<'a>(
        &self,
        path: impl Into<String>,
        contents: impl Into<String>,
        opts: ContainerWithNewFileOpts<'a>,
    ) -> Container {
        let mut query = self.selection.select("withNewFile");
        query = query.arg("path", path.into());
        query = query.arg("contents", contents.into());
        if let Some(permissions) = opts.permissions {
            query = query.arg("permissions", permissions);
        }
        if let Some(owner) = opts.owner {
            query = query.arg("owner", owner);
        }
        if let Some(inherit_owner) = opts.inherit_owner {
            query = query.arg("inheritOwner", inherit_owner);
        }
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a new container snapshot, with a directory added to its filesystem
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the written directory (e.g., "/tmp/directory").
    /// * `source` - Identifier of the directory to write
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_directory(&self, path: impl Into<String>, source: impl IntoID<Id>) -> Container {
        let mut query = self.selection.select("withDirectory");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a new container snapshot, with a directory added to its filesystem
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the written directory (e.g., "/tmp/directory").
    /// * `source` - Identifier of the directory to write
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_directory_opts<'a>(
        &self,
        path: impl Into<String>,
        source: impl IntoID<Id>,
        opts: ContainerWithDirectoryOpts<'a>,
    ) -> Container {
        let mut query = self.selection.select("withDirectory");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(exclude) = opts.exclude {
            query = query.arg("exclude", exclude);
        }
        if let Some(include) = opts.include {
            query = query.arg("include", include);
        }
        if let Some(gitignore) = opts.gitignore {
            query = query.arg("gitignore", gitignore);
        }
        if let Some(owner) = opts.owner {
            query = query.arg("owner", owner);
        }
        if let Some(inherit_owner) = opts.inherit_owner {
            query = query.arg("inheritOwner", inherit_owner);
        }
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        if let Some(permissions) = opts.permissions {
            query = query.arg("permissions", permissions);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a new container snapshot, with a directory removed from its filesystem
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the directory to remove (e.g., ".github/").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn without_directory(&self, path: impl Into<String>) -> Container {
        let mut query = self.selection.select("withoutDirectory");
        query = query.arg("path", path.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a new container snapshot, with a directory removed from its filesystem
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the directory to remove (e.g., ".github/").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn without_directory_opts(
        &self,
        path: impl Into<String>,
        opts: ContainerWithoutDirectoryOpts,
    ) -> Container {
        let mut query = self.selection.select("withoutDirectory");
        query = query.arg("path", path.into());
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// check if a file or directory exists
    ///
    /// # Arguments
    ///
    /// * `path` - Path to check (e.g., "/file.txt").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn exists(&self, path: impl Into<String>) -> Result<bool, DaggerError> {
        let mut query = self.selection.select("exists");
        query = query.arg("path", path.into());
        query.execute(self.graphql_client.clone()).await
    }
    /// check if a file or directory exists
    ///
    /// # Arguments
    ///
    /// * `path` - Path to check (e.g., "/file.txt").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn exists_opts(
        &self,
        path: impl Into<String>,
        opts: ContainerExistsOpts,
    ) -> Result<bool, DaggerError> {
        let mut query = self.selection.select("exists");
        query = query.arg("path", path.into());
        if let Some(expected_type) = opts.expected_type {
            query = query.arg("expectedType", expected_type);
        }
        if let Some(do_not_follow_symlinks) = opts.do_not_follow_symlinks {
            query = query.arg("doNotFollowSymlinks", do_not_follow_symlinks);
        }
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// Return file status
    ///
    /// # Arguments
    ///
    /// * `path` - Path to check (e.g., "/file.txt").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn stat(&self, path: impl Into<String>) -> Result<Option<Stat>, DaggerError> {
        let mut query = self.selection.select("stat");
        query = query.arg("path", path.into());
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| Stat {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Stat"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// Return file status
    ///
    /// # Arguments
    ///
    /// * `path` - Path to check (e.g., "/file.txt").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn stat_opts(
        &self,
        path: impl Into<String>,
        opts: ContainerStatOpts,
    ) -> Result<Option<Stat>, DaggerError> {
        let mut query = self.selection.select("stat");
        query = query.arg("path", path.into());
        if let Some(do_not_follow_symlinks) = opts.do_not_follow_symlinks {
            query = query.arg("doNotFollowSymlinks", do_not_follow_symlinks);
        }
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| Stat {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Stat"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// Raise an error.
    ///
    /// # Arguments
    ///
    /// * `err` - Message of the error to raise. If empty, the error will be ignored.
    pub fn with_error(&self, err: impl Into<String>) -> Container {
        let mut query = self.selection.select("withError");
        query = query.arg("err", err.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Execute a command in the container, and return a new snapshot of the container state after execution.
    ///
    /// # Arguments
    ///
    /// * `args` - Command to execute. Must be valid exec() arguments, not a shell command. Example: ["go", "run", "main.go"].
    ///
    /// To run a shell command, execute the shell and pass the shell command as argument. Example: ["sh", "-c", "ls -l | grep foo"]
    ///
    /// Defaults to the container's default arguments (see "defaultArgs" and "withDefaultArgs").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_exec(&self, args: Vec<impl Into<String>>) -> Container {
        let mut query = self.selection.select("withExec");
        query = query.arg(
            "args",
            args.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Execute a command in the container, and return a new snapshot of the container state after execution.
    ///
    /// # Arguments
    ///
    /// * `args` - Command to execute. Must be valid exec() arguments, not a shell command. Example: ["go", "run", "main.go"].
    ///
    /// To run a shell command, execute the shell and pass the shell command as argument. Example: ["sh", "-c", "ls -l | grep foo"]
    ///
    /// Defaults to the container's default arguments (see "defaultArgs" and "withDefaultArgs").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_exec_opts<'a>(
        &self,
        args: Vec<impl Into<String>>,
        opts: ContainerWithExecOpts<'a>,
    ) -> Container {
        let mut query = self.selection.select("withExec");
        query = query.arg(
            "args",
            args.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        if let Some(use_entrypoint) = opts.use_entrypoint {
            query = query.arg("useEntrypoint", use_entrypoint);
        }
        if let Some(stdin) = opts.stdin {
            query = query.arg("stdin", stdin);
        }
        if let Some(redirect_stdin) = opts.redirect_stdin {
            query = query.arg("redirectStdin", redirect_stdin);
        }
        if let Some(redirect_stdout) = opts.redirect_stdout {
            query = query.arg("redirectStdout", redirect_stdout);
        }
        if let Some(redirect_stderr) = opts.redirect_stderr {
            query = query.arg("redirectStderr", redirect_stderr);
        }
        if let Some(expect) = opts.expect {
            query = query.arg("expect", expect);
        }
        if let Some(disable_dagger_in_dagger) = opts.disable_dagger_in_dagger {
            query = query.arg("disableDaggerInDagger", disable_dagger_in_dagger);
        }
        if let Some(experimental_privileged_nesting) = opts.experimental_privileged_nesting {
            query = query.arg(
                "experimentalPrivilegedNesting",
                experimental_privileged_nesting,
            );
        }
        if let Some(dagger_in_dagger_new_session) = opts.dagger_in_dagger_new_session {
            query = query.arg("daggerInDaggerNewSession", dagger_in_dagger_new_session);
        }
        if let Some(insecure_root_capabilities) = opts.insecure_root_capabilities {
            query = query.arg("insecureRootCapabilities", insecure_root_capabilities);
        }
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        if let Some(no_init) = opts.no_init {
            query = query.arg("noInit", no_init);
        }
        if let Some(transparent_huge_pages) = opts.transparent_huge_pages {
            query = query.arg("transparentHugePages", transparent_huge_pages);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The buffered standard output stream of the last executed command
    /// Returns an error if no command was executed
    pub async fn stdout(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("stdout");
        query.execute(self.graphql_client.clone()).await
    }
    /// The buffered standard error stream of the last executed command
    /// Returns an error if no command was executed
    pub async fn stderr(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("stderr");
        query.execute(self.graphql_client.clone()).await
    }
    /// The combined buffered standard output and standard error stream of the last executed command
    /// Returns an error if no command was executed
    pub async fn combined_output(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("combinedOutput");
        query.execute(self.graphql_client.clone()).await
    }
    /// The exit code of the last executed command
    /// Returns an error if no command was executed
    pub async fn exit_code(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("exitCode");
        query.execute(self.graphql_client.clone()).await
    }
    /// Return a snapshot with a symlink
    ///
    /// # Arguments
    ///
    /// * `target` - Location of the file or directory to link to (e.g., "/existing/file").
    /// * `link_name` - Location where the symbolic link will be created (e.g., "/new-file-link").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_symlink(
        &self,
        target: impl Into<String>,
        link_name: impl Into<String>,
    ) -> Container {
        let mut query = self.selection.select("withSymlink");
        query = query.arg("target", target.into());
        query = query.arg("linkName", link_name.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a snapshot with a symlink
    ///
    /// # Arguments
    ///
    /// * `target` - Location of the file or directory to link to (e.g., "/existing/file").
    /// * `link_name` - Location where the symbolic link will be created (e.g., "/new-file-link").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_symlink_opts(
        &self,
        target: impl Into<String>,
        link_name: impl Into<String>,
        opts: ContainerWithSymlinkOpts,
    ) -> Container {
        let mut query = self.selection.select("withSymlink");
        query = query.arg("target", target.into());
        query = query.arg("linkName", link_name.into());
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container plus the given OCI annotation.
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the annotation.
    /// * `value` - The value of the annotation.
    pub fn with_annotation(&self, name: impl Into<String>, value: impl Into<String>) -> Container {
        let mut query = self.selection.select("withAnnotation");
        query = query.arg("name", name.into());
        query = query.arg("value", value.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container minus the given OCI annotation.
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the annotation.
    pub fn without_annotation(&self, name: impl Into<String>) -> Container {
        let mut query = self.selection.select("withoutAnnotation");
        query = query.arg("name", name.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Package the container state as an OCI image, and publish it to a registry
    /// Returns the fully qualified address of the published image, with digest
    ///
    /// # Arguments
    ///
    /// * `address` - The OCI address to publish to
    ///
    /// Same format as "docker push". Example: "registry.example.com/user/repo:tag"
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn publish(&self, address: impl Into<String>) -> Result<String, DaggerError> {
        let mut query = self.selection.select("publish");
        query = query.arg("address", address.into());
        query.execute(self.graphql_client.clone()).await
    }
    /// Package the container state as an OCI image, and publish it to a registry
    /// Returns the fully qualified address of the published image, with digest
    ///
    /// # Arguments
    ///
    /// * `address` - The OCI address to publish to
    ///
    /// Same format as "docker push". Example: "registry.example.com/user/repo:tag"
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn publish_opts(
        &self,
        address: impl Into<String>,
        opts: ContainerPublishOpts,
    ) -> Result<String, DaggerError> {
        let mut query = self.selection.select("publish");
        query = query.arg("address", address.into());
        if let Some(platform_variants) = opts.platform_variants {
            query = query.arg("platformVariants", platform_variants);
        }
        if let Some(forced_compression) = opts.forced_compression {
            query = query.arg("forcedCompression", forced_compression);
        }
        if let Some(media_types) = opts.media_types {
            query = query.arg("mediaTypes", media_types);
        }
        if let Some(registry_service) = opts.registry_service {
            query = query.arg("registryService", registry_service);
        }
        if let Some(protocol) = opts.protocol {
            query = query.arg("protocol", protocol);
        }
        if let Some(insecure_skip_tls_verify) = opts.insecure_skip_tls_verify {
            query = query.arg("insecureSkipTlsVerify", insecure_skip_tls_verify);
        }
        if let Some(source_date_epoch) = opts.source_date_epoch {
            query = query.arg("sourceDateEpoch", source_date_epoch);
        }
        if let Some(registry_auth_provider) = opts.registry_auth_provider {
            query = query.arg("registryAuthProvider", registry_auth_provider);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// The platform this container executes and publishes as.
    pub async fn platform(&self) -> Result<Platform, DaggerError> {
        let query = self.selection.select("platform");
        query.execute(self.graphql_client.clone()).await
    }
    /// Writes the container as an OCI tarball to the destination file path on the host.
    /// It can also export platform variants.
    ///
    /// # Arguments
    ///
    /// * `path` - Host's destination path (e.g., "./tarball").
    ///
    /// Path can be relative to the engine's workdir or absolute.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn export(&self, path: impl Into<String>) -> Result<String, DaggerError> {
        let mut query = self.selection.select("export");
        query = query.arg("path", path.into());
        query.execute(self.graphql_client.clone()).await
    }
    /// Writes the container as an OCI tarball to the destination file path on the host.
    /// It can also export platform variants.
    ///
    /// # Arguments
    ///
    /// * `path` - Host's destination path (e.g., "./tarball").
    ///
    /// Path can be relative to the engine's workdir or absolute.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn export_opts(
        &self,
        path: impl Into<String>,
        opts: ContainerExportOpts,
    ) -> Result<String, DaggerError> {
        let mut query = self.selection.select("export");
        query = query.arg("path", path.into());
        if let Some(platform_variants) = opts.platform_variants {
            query = query.arg("platformVariants", platform_variants);
        }
        if let Some(forced_compression) = opts.forced_compression {
            query = query.arg("forcedCompression", forced_compression);
        }
        if let Some(media_types) = opts.media_types {
            query = query.arg("mediaTypes", media_types);
        }
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        if let Some(source_date_epoch) = opts.source_date_epoch {
            query = query.arg("sourceDateEpoch", source_date_epoch);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// Exports the container as an image to the host's container image store.
    ///
    /// # Arguments
    ///
    /// * `name` - Name of image to export to in the host's store
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn export_image(&self, name: impl Into<String>) -> Result<Void, DaggerError> {
        let mut query = self.selection.select("exportImage");
        query = query.arg("name", name.into());
        query.execute(self.graphql_client.clone()).await
    }
    /// Exports the container as an image to the host's container image store.
    ///
    /// # Arguments
    ///
    /// * `name` - Name of image to export to in the host's store
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn export_image_opts(
        &self,
        name: impl Into<String>,
        opts: ContainerExportImageOpts,
    ) -> Result<Void, DaggerError> {
        let mut query = self.selection.select("exportImage");
        query = query.arg("name", name.into());
        if let Some(platform_variants) = opts.platform_variants {
            query = query.arg("platformVariants", platform_variants);
        }
        if let Some(forced_compression) = opts.forced_compression {
            query = query.arg("forcedCompression", forced_compression);
        }
        if let Some(media_types) = opts.media_types {
            query = query.arg("mediaTypes", media_types);
        }
        if let Some(source_date_epoch) = opts.source_date_epoch {
            query = query.arg("sourceDateEpoch", source_date_epoch);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// Package the container state as an OCI image, and return it as a tar archive
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn as_tarball(&self) -> File {
        let query = self.selection.select("asTarball");
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Package the container state as an OCI image, and return it as a tar archive
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn as_tarball_opts(&self, opts: ContainerAsTarballOpts) -> File {
        let mut query = self.selection.select("asTarball");
        if let Some(platform_variants) = opts.platform_variants {
            query = query.arg("platformVariants", platform_variants);
        }
        if let Some(forced_compression) = opts.forced_compression {
            query = query.arg("forcedCompression", forced_compression);
        }
        if let Some(media_types) = opts.media_types {
            query = query.arg("mediaTypes", media_types);
        }
        if let Some(source_date_epoch) = opts.source_date_epoch {
            query = query.arg("sourceDateEpoch", source_date_epoch);
        }
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Reads the container from an OCI tarball.
    ///
    /// # Arguments
    ///
    /// * `source` - File to read the container from.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn import(&self, source: impl IntoID<Id>) -> Container {
        let mut query = self.selection.select("import");
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Reads the container from an OCI tarball.
    ///
    /// # Arguments
    ///
    /// * `source` - File to read the container from.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn import_opts<'a>(
        &self,
        source: impl IntoID<Id>,
        opts: ContainerImportOpts<'a>,
    ) -> Container {
        let mut query = self.selection.select("import");
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(tag) = opts.tag {
            query = query.arg("tag", tag);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Attach credentials for future publishing to a registry. Use in combination with publish
    ///
    /// # Arguments
    ///
    /// * `address` - The image address that needs authentication. Same format as "docker push". Example: "registry.dagger.io/dagger:latest"
    /// * `username` - The username to authenticate with. Example: "alice"
    /// * `secret` - The API key, password or token to authenticate to this registry
    pub fn with_registry_auth(
        &self,
        address: impl Into<String>,
        username: impl Into<String>,
        secret: impl IntoID<Id>,
    ) -> Container {
        let mut query = self.selection.select("withRegistryAuth");
        query = query.arg("address", address.into());
        query = query.arg("username", username.into());
        query = query.arg_lazy(
            "secret",
            Box::new(move || {
                let secret = secret.clone();
                Box::pin(async move { secret.into_id().await.unwrap().quote() })
            }),
        );
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this container without the registry authentication of a given address.
    ///
    /// # Arguments
    ///
    /// * `address` - Registry's address to remove the authentication from.
    ///
    /// Formatted as [host]/[user]/[repo]:[tag] (e.g. docker.io/dagger/dagger:main).
    pub fn without_registry_auth(&self, address: impl Into<String>) -> Container {
        let mut query = self.selection.select("withoutRegistryAuth");
        query = query.arg("address", address.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The reference of the image this container was created from, pinned by digest (e.g., "docker.io/library/alpine:3.20@sha256:..."). Can only be retrieved immediately after the 'Container.From' call.
    /// References that resolve to the same image share one cached result, so the repository and tag may be those of any such reference. The digest always identifies this image.
    /// After 'Container.import' with a tag, it returns that tag instead, without a digest.
    pub async fn image_ref(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("imageRef");
        query.execute(self.graphql_client.clone()).await
    }
    /// Computes and returns the manifest for this container as a File.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn manifest(&self) -> File {
        let query = self.selection.select("manifest");
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Computes and returns the manifest for this container as a File.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn manifest_opts(&self, opts: ContainerManifestOpts) -> File {
        let mut query = self.selection.select("manifest");
        if let Some(forced_compression) = opts.forced_compression {
            query = query.arg("forcedCompression", forced_compression);
        }
        if let Some(media_types) = opts.media_types {
            query = query.arg("mediaTypes", media_types);
        }
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns the image layer or configuration blob with the given digest as a File.
    ///
    /// # Arguments
    ///
    /// * `id` - Digest of the layer or configuration blob (e.g. "sha256:abc123...").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn layer(&self, id: impl Into<String>) -> File {
        let mut query = self.selection.select("layer");
        query = query.arg("id", id.into());
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns the image layer or configuration blob with the given digest as a File.
    ///
    /// # Arguments
    ///
    /// * `id` - Digest of the layer or configuration blob (e.g. "sha256:abc123...").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn layer_opts(&self, id: impl Into<String>, opts: ContainerLayerOpts) -> File {
        let mut query = self.selection.select("layer");
        query = query.arg("id", id.into());
        if let Some(forced_compression) = opts.forced_compression {
            query = query.arg("forcedCompression", forced_compression);
        }
        if let Some(media_types) = opts.media_types {
            query = query.arg("mediaTypes", media_types);
        }
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Expose a network port. Like EXPOSE in Dockerfile (but with healthcheck support)
    /// Exposed ports serve two purposes:
    /// - For health checks and introspection, when running services
    /// - For setting the EXPOSE OCI field when publishing the container
    ///
    /// # Arguments
    ///
    /// * `port` - Port number to expose. Example: 8080
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_exposed_port(&self, port: isize) -> Container {
        let mut query = self.selection.select("withExposedPort");
        query = query.arg("port", port);
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Expose a network port. Like EXPOSE in Dockerfile (but with healthcheck support)
    /// Exposed ports serve two purposes:
    /// - For health checks and introspection, when running services
    /// - For setting the EXPOSE OCI field when publishing the container
    ///
    /// # Arguments
    ///
    /// * `port` - Port number to expose. Example: 8080
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_exposed_port_opts<'a>(
        &self,
        port: isize,
        opts: ContainerWithExposedPortOpts<'a>,
    ) -> Container {
        let mut query = self.selection.select("withExposedPort");
        query = query.arg("port", port);
        if let Some(protocol) = opts.protocol {
            query = query.arg("protocol", protocol);
        }
        if let Some(description) = opts.description {
            query = query.arg("description", description);
        }
        if let Some(experimental_skip_healthcheck) = opts.experimental_skip_healthcheck {
            query = query.arg("experimentalSkipHealthcheck", experimental_skip_healthcheck);
        }
        if let Some(name) = opts.name {
            query = query.arg("name", name);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Unexpose a previously exposed port.
    ///
    /// # Arguments
    ///
    /// * `port` - Port number to unexpose
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn without_exposed_port(&self, port: isize) -> Container {
        let mut query = self.selection.select("withoutExposedPort");
        query = query.arg("port", port);
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Unexpose a previously exposed port.
    ///
    /// # Arguments
    ///
    /// * `port` - Port number to unexpose
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn without_exposed_port_opts(
        &self,
        port: isize,
        opts: ContainerWithoutExposedPortOpts,
    ) -> Container {
        let mut query = self.selection.select("withoutExposedPort");
        query = query.arg("port", port);
        if let Some(protocol) = opts.protocol {
            query = query.arg("protocol", protocol);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Expose a unix socket when the container runs as a service. An OCI label keeps it, so that a published image keeps it.
    /// The service gets an endpoint for it, named for its file name without extension: "/run/docker.sock" is "docker".
    /// The service is ready only when the socket accepts connections.
    ///
    /// # Arguments
    ///
    /// * `path` - Absolute path of the socket in the container. Example: "/run/docker.sock"
    pub fn with_exposed_unix_socket(&self, path: impl Into<String>) -> Container {
        let mut query = self.selection.select("withExposedUnixSocket");
        query = query.arg("path", path.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Unexpose a previously exposed unix socket.
    ///
    /// # Arguments
    ///
    /// * `path` - Absolute path of the socket to unexpose.
    pub fn without_exposed_unix_socket(&self, path: impl Into<String>) -> Container {
        let mut query = self.selection.select("withoutExposedUnixSocket");
        query = query.arg("path", path.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves the list of exposed ports.
    /// This includes ports already exposed by the image, even if not explicitly added with dagger.
    pub async fn exposed_ports(&self) -> Result<Vec<Port>, DaggerError> {
        let query = self.selection.select("exposedPorts");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| Port {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("Port"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Establish a runtime dependency from a container to a network service.
    /// The service will be started automatically when needed and detached when it is no longer needed, executing the default command if none is set.
    /// The service will be reachable from the container via the provided hostname alias.
    /// The service dependency will also convey to any files or directories produced by the container.
    ///
    /// # Arguments
    ///
    /// * `alias` - Hostname that will resolve to the target service (only accessible from within this container)
    /// * `service` - The target service
    pub fn with_service_binding(
        &self,
        alias: impl Into<String>,
        service: impl IntoID<Id>,
    ) -> Container {
        let mut query = self.selection.select("withServiceBinding");
        query = query.arg("alias", alias.into());
        query = query.arg_lazy(
            "service",
            Box::new(move || {
                let service = service.clone();
                Box::pin(async move { service.into_id().await.unwrap().quote() })
            }),
        );
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Set the default command to invoke for the container's terminal API.
    ///
    /// # Arguments
    ///
    /// * `args` - The args of the command.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_default_terminal_cmd(&self, args: Vec<impl Into<String>>) -> Container {
        let mut query = self.selection.select("withDefaultTerminalCmd");
        query = query.arg(
            "args",
            args.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Set the default command to invoke for the container's terminal API.
    ///
    /// # Arguments
    ///
    /// * `args` - The args of the command.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_default_terminal_cmd_opts(
        &self,
        args: Vec<impl Into<String>>,
        opts: ContainerWithDefaultTerminalCmdOpts,
    ) -> Container {
        let mut query = self.selection.select("withDefaultTerminalCmd");
        query = query.arg(
            "args",
            args.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        if let Some(disable_dagger_in_dagger) = opts.disable_dagger_in_dagger {
            query = query.arg("disableDaggerInDagger", disable_dagger_in_dagger);
        }
        if let Some(experimental_privileged_nesting) = opts.experimental_privileged_nesting {
            query = query.arg(
                "experimentalPrivilegedNesting",
                experimental_privileged_nesting,
            );
        }
        if let Some(insecure_root_capabilities) = opts.insecure_root_capabilities {
            query = query.arg("insecureRootCapabilities", insecure_root_capabilities);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Set the shell used by terminal() and withRun().
    ///
    /// # Arguments
    ///
    /// * `interactive` - Command arguments for interactive use. Example: ["sh"].
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_shell(&self, interactive: Vec<impl Into<String>>) -> Container {
        let mut query = self.selection.select("withShell");
        query = query.arg(
            "interactive",
            interactive
                .into_iter()
                .map(|i| i.into())
                .collect::<Vec<String>>(),
        );
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Set the shell used by terminal() and withRun().
    ///
    /// # Arguments
    ///
    /// * `interactive` - Command arguments for interactive use. Example: ["sh"].
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_shell_opts<'a>(
        &self,
        interactive: Vec<impl Into<String>>,
        opts: ContainerWithShellOpts<'a>,
    ) -> Container {
        let mut query = self.selection.select("withShell");
        query = query.arg(
            "interactive",
            interactive
                .into_iter()
                .map(|i| i.into())
                .collect::<Vec<String>>(),
        );
        if let Some(batch) = opts.batch {
            query = query.arg("batch", batch);
        }
        if let Some(disable_dagger_in_dagger) = opts.disable_dagger_in_dagger {
            query = query.arg("disableDaggerInDagger", disable_dagger_in_dagger);
        }
        if let Some(experimental_privileged_nesting) = opts.experimental_privileged_nesting {
            query = query.arg(
                "experimentalPrivilegedNesting",
                experimental_privileged_nesting,
            );
        }
        if let Some(insecure_root_capabilities) = opts.insecure_root_capabilities {
            query = query.arg("insecureRootCapabilities", insecure_root_capabilities);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return the configured shell command. Defaults to ["sh"].
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn shell(&self) -> Command {
        let query = self.selection.select("shell");
        Command {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return the configured shell command. Defaults to ["sh"].
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn shell_opts(&self, opts: ContainerShellOpts) -> Command {
        let mut query = self.selection.select("shell");
        if let Some(batch) = opts.batch {
            query = query.arg("batch", batch);
        }
        Command {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Execute a script with the configured batch shell and return the modified container.
    ///
    /// # Arguments
    ///
    /// * `command` - Script to append to the shell command as one argument.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_run(&self, command: impl Into<String>) -> Container {
        let mut query = self.selection.select("withRun");
        query = query.arg("command", command.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Execute a script with the configured batch shell and return the modified container.
    ///
    /// # Arguments
    ///
    /// * `command` - Script to append to the shell command as one argument.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_run_opts<'a>(
        &self,
        command: impl Into<String>,
        opts: ContainerWithRunOpts<'a>,
    ) -> Container {
        let mut query = self.selection.select("withRun");
        query = query.arg("command", command.into());
        if let Some(shell) = opts.shell {
            query = query.arg("shell", shell);
        }
        if let Some(disable_dagger_in_dagger) = opts.disable_dagger_in_dagger {
            query = query.arg("disableDaggerInDagger", disable_dagger_in_dagger);
        }
        if let Some(experimental_privileged_nesting) = opts.experimental_privileged_nesting {
            query = query.arg(
                "experimentalPrivilegedNesting",
                experimental_privileged_nesting,
            );
        }
        if let Some(insecure_root_capabilities) = opts.insecure_root_capabilities {
            query = query.arg("insecureRootCapabilities", insecure_root_capabilities);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Opens an interactive terminal for this container using its configured default terminal command if not overridden by args (or sh as a fallback default).
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn terminal(&self) -> Container {
        let query = self.selection.select("terminal");
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Opens an interactive terminal for this container using its configured default terminal command if not overridden by args (or sh as a fallback default).
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn terminal_opts<'a>(&self, opts: ContainerTerminalOpts<'a>) -> Container {
        let mut query = self.selection.select("terminal");
        if let Some(cmd) = opts.cmd {
            query = query.arg("cmd", cmd);
        }
        if let Some(disable_dagger_in_dagger) = opts.disable_dagger_in_dagger {
            query = query.arg("disableDaggerInDagger", disable_dagger_in_dagger);
        }
        if let Some(experimental_privileged_nesting) = opts.experimental_privileged_nesting {
            query = query.arg(
                "experimentalPrivilegedNesting",
                experimental_privileged_nesting,
            );
        }
        if let Some(insecure_root_capabilities) = opts.insecure_root_capabilities {
            query = query.arg("insecureRootCapabilities", insecure_root_capabilities);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Configures all GPUs available on the host to be accessible to this container.
    /// This currently works with NVIDIA devices only, and requires the engine to run with GPU support enabled.
    pub fn with_gpu(&self) -> Container {
        let query = self.selection.select("withGpu");
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Configures the provided list of devices to be accessible to this container.
    /// This currently works for Nvidia devices only.
    ///
    /// # Arguments
    ///
    /// * `devices` - List of devices to be accessible to this container.
    pub fn experimental_with_gpu(&self, devices: Vec<impl Into<String>>) -> Container {
        let mut query = self.selection.select("experimentalWithGpu");
        query = query.arg(
            "devices",
            devices
                .into_iter()
                .map(|i| i.into())
                .collect::<Vec<String>>(),
        );
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Configures all available GPUs on the host to be accessible to this container.
    /// This currently works for Nvidia devices only.
    pub fn experimental_with_all_gpus(&self) -> Container {
        let query = self.selection.select("experimentalWithAllGpus");
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Turn the container into a Service.
    /// Be sure to set any exposed ports before this conversion.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn as_service(&self) -> Service {
        let query = self.selection.select("asService");
        Service {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Turn the container into a Service.
    /// Be sure to set any exposed ports before this conversion.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn as_service_opts<'a>(&self, opts: ContainerAsServiceOpts<'a>) -> Service {
        let mut query = self.selection.select("asService");
        if let Some(args) = opts.args {
            query = query.arg("args", args);
        }
        if let Some(use_entrypoint) = opts.use_entrypoint {
            query = query.arg("useEntrypoint", use_entrypoint);
        }
        if let Some(disable_dagger_in_dagger) = opts.disable_dagger_in_dagger {
            query = query.arg("disableDaggerInDagger", disable_dagger_in_dagger);
        }
        if let Some(experimental_privileged_nesting) = opts.experimental_privileged_nesting {
            query = query.arg(
                "experimentalPrivilegedNesting",
                experimental_privileged_nesting,
            );
        }
        if let Some(dagger_in_dagger_new_session) = opts.dagger_in_dagger_new_session {
            query = query.arg("daggerInDaggerNewSession", dagger_in_dagger_new_session);
        }
        if let Some(insecure_root_capabilities) = opts.insecure_root_capabilities {
            query = query.arg("insecureRootCapabilities", insecure_root_capabilities);
        }
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        if let Some(no_init) = opts.no_init {
            query = query.arg("noInit", no_init);
        }
        Service {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Turn the container into a stdio server: an endpoint that starts a new process for each connection.
    /// The connection is the stdin and the stdout of the process. Its stderr goes to the logs.
    /// When the process exits with an error, the connection is aborted with that error.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn as_stdio_server(&self) -> ServiceEndpoint {
        let query = self.selection.select("asStdioServer");
        ServiceEndpoint {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Turn the container into a stdio server: an endpoint that starts a new process for each connection.
    /// The connection is the stdin and the stdout of the process. Its stderr goes to the logs.
    /// When the process exits with an error, the connection is aborted with that error.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn as_stdio_server_opts<'a>(
        &self,
        opts: ContainerAsStdioServerOpts<'a>,
    ) -> ServiceEndpoint {
        let mut query = self.selection.select("asStdioServer");
        if let Some(args) = opts.args {
            query = query.arg("args", args);
        }
        if let Some(use_entrypoint) = opts.use_entrypoint {
            query = query.arg("useEntrypoint", use_entrypoint);
        }
        if let Some(disable_dagger_in_dagger) = opts.disable_dagger_in_dagger {
            query = query.arg("disableDaggerInDagger", disable_dagger_in_dagger);
        }
        if let Some(dagger_in_dagger_new_session) = opts.dagger_in_dagger_new_session {
            query = query.arg("daggerInDaggerNewSession", dagger_in_dagger_new_session);
        }
        if let Some(insecure_root_capabilities) = opts.insecure_root_capabilities {
            query = query.arg("insecureRootCapabilities", insecure_root_capabilities);
        }
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        if let Some(no_init) = opts.no_init {
            query = query.arg("noInit", no_init);
        }
        ServiceEndpoint {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Starts a Service and creates a tunnel that forwards traffic from the caller's network to that service.
    /// Be sure to set any exposed ports before calling this api.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn up(&self) -> Result<Void, DaggerError> {
        let query = self.selection.select("up");
        query.execute(self.graphql_client.clone()).await
    }
    /// Starts a Service and creates a tunnel that forwards traffic from the caller's network to that service.
    /// Be sure to set any exposed ports before calling this api.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn up_opts<'a>(&self, opts: ContainerUpOpts<'a>) -> Result<Void, DaggerError> {
        let mut query = self.selection.select("up");
        if let Some(random) = opts.random {
            query = query.arg("random", random);
        }
        if let Some(ports) = opts.ports {
            query = query.arg("ports", ports);
        }
        if let Some(args) = opts.args {
            query = query.arg("args", args);
        }
        if let Some(use_entrypoint) = opts.use_entrypoint {
            query = query.arg("useEntrypoint", use_entrypoint);
        }
        if let Some(disable_dagger_in_dagger) = opts.disable_dagger_in_dagger {
            query = query.arg("disableDaggerInDagger", disable_dagger_in_dagger);
        }
        if let Some(experimental_privileged_nesting) = opts.experimental_privileged_nesting {
            query = query.arg(
                "experimentalPrivilegedNesting",
                experimental_privileged_nesting,
            );
        }
        if let Some(dagger_in_dagger_new_session) = opts.dagger_in_dagger_new_session {
            query = query.arg("daggerInDaggerNewSession", dagger_in_dagger_new_session);
        }
        if let Some(insecure_root_capabilities) = opts.insecure_root_capabilities {
            query = query.arg("insecureRootCapabilities", insecure_root_capabilities);
        }
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        if let Some(no_init) = opts.no_init {
            query = query.arg("noInit", no_init);
        }
        if let Some(all_interfaces) = opts.all_interfaces {
            query = query.arg("allInterfaces", all_interfaces);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// Set an environment variable to the URL of an endpoint of a bound service, for example "http://http.api:8080".
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the environment variable.
    /// * `alias` - The alias of the service binding.
    /// * `endpoint` - The name of the endpoint.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_service_endpoint_variable(
        &self,
        name: impl Into<String>,
        alias: impl Into<String>,
        endpoint: impl Into<String>,
    ) -> Container {
        let mut query = self.selection.select("withServiceEndpointVariable");
        query = query.arg("name", name.into());
        query = query.arg("alias", alias.into());
        query = query.arg("endpoint", endpoint.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Set an environment variable to the URL of an endpoint of a bound service, for example "http://http.api:8080".
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the environment variable.
    /// * `alias` - The alias of the service binding.
    /// * `endpoint` - The name of the endpoint.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_service_endpoint_variable_opts<'a>(
        &self,
        name: impl Into<String>,
        alias: impl Into<String>,
        endpoint: impl Into<String>,
        opts: ContainerWithServiceEndpointVariableOpts<'a>,
    ) -> Container {
        let mut query = self.selection.select("withServiceEndpointVariable");
        query = query.arg("name", name.into());
        query = query.arg("alias", alias.into());
        query = query.arg("endpoint", endpoint.into());
        if let Some(scheme) = opts.scheme {
            query = query.arg("scheme", scheme);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Exportable for Container {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
    fn export(
        &self,
        path: impl Into<String>,
    ) -> impl core::future::Future<Output = Result<String, DaggerError>> + Send {
        let mut query = self.selection.select("export");
        query = query.arg("path", path.into());
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
impl Node for Container {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
impl Syncer for Container {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
    fn sync(&self) -> impl core::future::Future<Output = Result<Self, DaggerError>> + Send {
        let query = self.selection.select("sync");
        let proc = self.proc.clone();
        let graphql_client = self.graphql_client.clone();
        async move {
            let id: Id = query.execute(graphql_client.clone()).await?;
            Ok(Self {
                proc,
                selection: query
                    .root()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("Container"),
                graphql_client,
            })
        }
    }
}
#[derive(Clone)]
pub struct ContainerRegistryAuthProvider {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for ContainerRegistryAuthProvider {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for ContainerRegistryAuthProvider {
    fn graphql_type() -> &'static str {
        "ContainerRegistryAuthProvider"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl ContainerRegistryAuthProvider {
    /// A unique identifier for this ContainerRegistryAuthProvider.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The dedicated socket of this host provider. Custom providers cannot expose their underlying socket.
    pub fn socket(&self) -> Socket {
        let query = self.selection.select("socket");
        Socket {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for ContainerRegistryAuthProvider {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct CurrentModule {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct CurrentModuleWorkdirOpts<'a> {
    /// Exclude artifacts that match the given pattern (e.g., ["node_modules/", ".git*"]).
    #[builder(setter(into, strip_option), default)]
    pub exclude: Option<Vec<&'a str>>,
    /// Apply .gitignore filter rules inside the directory
    #[builder(setter(into, strip_option), default)]
    pub gitignore: Option<bool>,
    /// Include only artifacts that match the given pattern (e.g., ["app/", "package.*"]).
    #[builder(setter(into, strip_option), default)]
    pub include: Option<Vec<&'a str>>,
}
impl IntoID<Id> for CurrentModule {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for CurrentModule {
    fn graphql_type() -> &'static str {
        "CurrentModule"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl CurrentModule {
    /// A unique identifier for this CurrentModule.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The module's context directory loaded into the engine (plus any generated code that may have been created).
    /// It holds the module's source code and every other file the engine loaded for the module, at their paths relative to the context root. Use sourceSubpath to locate the source code in it.
    pub fn context_directory(&self) -> Directory {
        let query = self.selection.select("contextDirectory");
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The dependencies of the module.
    pub async fn dependencies(&self) -> Result<Vec<Module>, DaggerError> {
        let query = self.selection.select("dependencies");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| Module {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("Module"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// The generated files and directories made on top of the module source's context directory.
    pub fn generated_context_directory(&self) -> Directory {
        let query = self.selection.select("generatedContextDirectory");
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The Git ref of the module's source: the resolved commit of a Git source, or the HEAD of the repository that contains a local source. Null for a Directory source, or a local source outside a Git repository.
    /// Its asRepository pins HEAD to that commit. For a local source, the repository holds the whole checkout, including files the module does not load, so asRepository.uncommitted lists the uncommitted changes of the whole checkout.
    /// For a Git source loaded from a private remote, asRepository and tree are read without the credentials of the client that loaded the module and may fail to authenticate; commitSha needs none.
    /// A local repository is read when this field is first selected for a module load, not when the module loads: a file changed in between can differ from the module's contextDirectory.
    /// A function result cached across sessions is not recomputed when the repository changes: use the PER_SESSION or NEVER cache policy for a function that returns what it reads from this field.
    pub async fn git_ref(&self) -> Result<Option<GitRef>, DaggerError> {
        let query = self.selection.select("gitRef");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| GitRef {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("GitRef"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// The name of the module being executed in
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// The names the engine gives this module's own declarations: the same as its source's ModuleSource.naming, for module runtimes, which have no ModuleSource.
    /// It answers for the module under its own name (ModuleSource.moduleName), by the naming rules of the version the module is named by. A workspace or toolchain that loads the module under another name namespaces its types under that name instead, which this doesn't reflect.
    pub fn naming(&self) -> ModuleNaming {
        let query = self.selection.select("naming");
        ModuleNaming {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The directory containing the module's source code loaded into the engine (plus any generated code that may have been created).
    pub fn source(&self) -> Directory {
        let query = self.selection.select("source");
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The path to the directory containing the module's source code, relative to the context directory.
    pub async fn source_subpath(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("sourceSubpath");
        query.execute(self.graphql_client.clone()).await
    }
    /// Load a directory from the module's scratch working directory, including any changes that may have been made to it during module function execution.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the directory to access (e.g., ".").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn workdir(&self, path: impl Into<String>) -> Directory {
        let mut query = self.selection.select("workdir");
        query = query.arg("path", path.into());
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Load a directory from the module's scratch working directory, including any changes that may have been made to it during module function execution.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the directory to access (e.g., ".").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn workdir_opts<'a>(
        &self,
        path: impl Into<String>,
        opts: CurrentModuleWorkdirOpts<'a>,
    ) -> Directory {
        let mut query = self.selection.select("workdir");
        query = query.arg("path", path.into());
        if let Some(exclude) = opts.exclude {
            query = query.arg("exclude", exclude);
        }
        if let Some(include) = opts.include {
            query = query.arg("include", include);
        }
        if let Some(gitignore) = opts.gitignore {
            query = query.arg("gitignore", gitignore);
        }
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Load a file from the module's scratch working directory, including any changes that may have been made to it during module function execution.Load a file from the module's scratch working directory, including any changes that may have been made to it during module function execution.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the file to retrieve (e.g., "README.md").
    pub fn workdir_file(&self, path: impl Into<String>) -> File {
        let mut query = self.selection.select("workdirFile");
        query = query.arg("path", path.into());
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for CurrentModule {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct DiffStat {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for DiffStat {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for DiffStat {
    fn graphql_type() -> &'static str {
        "DiffStat"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl DiffStat {
    /// A unique identifier for this DiffStat.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Path of the changed file or directory.
    pub async fn path(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("path");
        query.execute(self.graphql_client.clone()).await
    }
    /// Previous path of the file, set only for renames.
    pub async fn old_path(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("oldPath");
        query.execute(self.graphql_client.clone()).await
    }
    /// Type of change.
    pub async fn kind(&self) -> Result<DiffStatKind, DaggerError> {
        let query = self.selection.select("kind");
        query.execute(self.graphql_client.clone()).await
    }
    /// Number of added lines for this path.
    pub async fn added_lines(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("addedLines");
        query.execute(self.graphql_client.clone()).await
    }
    /// Number of removed lines for this path.
    pub async fn removed_lines(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("removedLines");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for DiffStat {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Directory {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct DirectoryEntriesOpts<'a> {
    /// Location of the directory to look at (e.g., "/src").
    #[builder(setter(into, strip_option), default)]
    pub path: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct DirectorySearchOpts<'a> {
    /// Allow the . pattern to match newlines in multiline mode.
    #[builder(setter(into, strip_option), default)]
    pub dotall: Option<bool>,
    /// Only return matching files, not lines and content
    #[builder(setter(into, strip_option), default)]
    pub files_only: Option<bool>,
    /// Glob patterns to match (e.g., "*.md")
    #[builder(setter(into, strip_option), default)]
    pub globs: Option<Vec<&'a str>>,
    /// Enable case-insensitive matching.
    #[builder(setter(into, strip_option), default)]
    pub insensitive: Option<bool>,
    /// Limit the number of results to return.
    /// Without a limit, a search matching more than 2000 results fails; a limit replaces that cap, truncating the results instead. Either way, a search whose results (paths, matched lines and submatches) exceed about 8 MiB fails.
    #[builder(setter(into, strip_option), default)]
    pub limit: Option<isize>,
    /// Interpret the pattern as a literal string instead of a regular expression.
    #[builder(setter(into, strip_option), default)]
    pub literal: Option<bool>,
    /// Enable searching across multiple lines.
    #[builder(setter(into, strip_option), default)]
    pub multiline: Option<bool>,
    /// Directory or file paths to search
    #[builder(setter(into, strip_option), default)]
    pub paths: Option<Vec<&'a str>>,
    /// Skip hidden files (files starting with .).
    #[builder(setter(into, strip_option), default)]
    pub skip_hidden: Option<bool>,
    /// Honor .gitignore, .ignore, and .rgignore files.
    #[builder(setter(into, strip_option), default)]
    pub skip_ignored: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct DirectoryWithFileOpts<'a> {
    /// A user:group to set for the copied directory and its contents.
    /// The user and group can either be an ID (1000:1000) or a name (foo:bar).
    /// If the group is omitted, it defaults to the same as the user.
    #[builder(setter(into, strip_option), default)]
    pub owner: Option<&'a str>,
    /// Permission given to the copied file (e.g., 0600).
    #[builder(setter(into, strip_option), default)]
    pub permissions: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct DirectoryWithFilesOpts {
    /// Permission given to the copied files (e.g., 0600).
    #[builder(setter(into, strip_option), default)]
    pub permissions: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct DirectoryWithNewFileOpts {
    /// Permissions of the new file. Example: 0600
    #[builder(setter(into, strip_option), default)]
    pub permissions: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct DirectoryExistsOpts {
    /// If specified, do not follow symlinks.
    #[builder(setter(into, strip_option), default)]
    pub do_not_follow_symlinks: Option<bool>,
    /// If specified, also validate the type of file (e.g. "REGULAR_TYPE", "DIRECTORY_TYPE", or "SYMLINK_TYPE").
    #[builder(setter(into, strip_option), default)]
    pub expected_type: Option<ExistsType>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct DirectoryStatOpts {
    /// If specified, do not follow symlinks.
    #[builder(setter(into, strip_option), default)]
    pub do_not_follow_symlinks: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct DirectoryDirectoryOpts {
    /// Repair symlinks that directory selection would break. Copy targets from this directory into the result. Preserve working relative links and links that already have no target.
    #[builder(setter(into, strip_option), default)]
    pub resolve_broken_symlinks: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct DirectoryWithDirectoryOpts<'a> {
    /// Exclude artifacts that match the given pattern (e.g., ["node_modules/", ".git*"]).
    #[builder(setter(into, strip_option), default)]
    pub exclude: Option<Vec<&'a str>>,
    /// Apply .gitignore filter rules inside the directory
    #[builder(setter(into, strip_option), default)]
    pub gitignore: Option<bool>,
    /// Include only artifacts that match the given pattern (e.g., ["app/", "package.*"]).
    #[builder(setter(into, strip_option), default)]
    pub include: Option<Vec<&'a str>>,
    /// A user:group to set for the copied directory and its contents.
    /// The user and group can either be an ID (1000:1000) or a name (foo:bar).
    /// If the group is omitted, it defaults to the same as the user.
    #[builder(setter(into, strip_option), default)]
    pub owner: Option<&'a str>,
    /// Permission given to the copied directory and contents (e.g., 0755).
    #[builder(setter(into, strip_option), default)]
    pub permissions: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct DirectoryFilterOpts<'a> {
    /// If set, paths matching one of these glob patterns is excluded from the new snapshot. Example: ["node_modules/", ".git*", ".env"]
    #[builder(setter(into, strip_option), default)]
    pub exclude: Option<Vec<&'a str>>,
    /// If set, apply .gitignore rules when filtering the directory.
    #[builder(setter(into, strip_option), default)]
    pub gitignore: Option<bool>,
    /// If set, only paths matching one of these glob patterns is included in the new snapshot. Example: (e.g., ["app/", "package.*"]).
    #[builder(setter(into, strip_option), default)]
    pub include: Option<Vec<&'a str>>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct DirectoryWithNewDirectoryOpts {
    /// Permission granted to the created directory (e.g., 0777).
    #[builder(setter(into, strip_option), default)]
    pub permissions: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct DirectoryExportOpts {
    /// If true, then the host directory will be wiped clean before exporting so that it exactly matches the directory being exported; this means it will delete any files on the host that aren't in the exported dir. If false (the default), the contents of the directory will be merged with any existing contents of the host directory, leaving any existing files on the host that aren't in the exported directory alone.
    #[builder(setter(into, strip_option), default)]
    pub wipe: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct DirectoryDockerBuildOpts<'a> {
    /// Build arguments to use in the build.
    #[builder(setter(into, strip_option), default)]
    pub build_args: Option<Vec<BuildArg>>,
    /// Path to the Dockerfile to use (e.g., "frontend.Dockerfile").
    #[builder(setter(into, strip_option), default)]
    pub dockerfile: Option<&'a str>,
    /// If set, skip the automatic init process injected into containers created by RUN statements.
    /// This should only be used if the user requires that their exec processes be the pid 1 process in the container. Otherwise it may result in unexpected behavior.
    #[builder(setter(into, strip_option), default)]
    pub no_init: Option<bool>,
    /// The platform to build.
    #[builder(setter(into, strip_option), default)]
    pub platform: Option<Platform>,
    /// Secrets to pass to the build.
    /// They will be mounted at /run/secrets/[secret-name].
    #[builder(setter(into, strip_option), default)]
    pub secrets: Option<Vec<Id>>,
    /// A socket to use for SSH authentication during the build
    /// (e.g., for Dockerfile RUN --mount=type=ssh instructions).
    /// Typically obtained via host.unixSocket() pointing to the SSH_AUTH_SOCK.
    #[builder(setter(into, strip_option), default)]
    pub ssh: Option<Id>,
    /// Target build stage to build.
    #[builder(setter(into, strip_option), default)]
    pub target: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct DirectoryWithPatchOpts {
    /// How to handle hunks that no longer apply to the target content: fail (default), or apply what fits and leave git-style conflict markers where it doesn't.
    #[builder(setter(into, strip_option), default)]
    pub on_conflict: Option<PatchConflict>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct DirectoryWithPatchFileOpts {
    /// How to handle hunks that no longer apply to the target content: fail (default), or apply what fits and leave git-style conflict markers where it doesn't.
    #[builder(setter(into, strip_option), default)]
    pub on_conflict: Option<PatchConflict>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct DirectoryAsWorkspaceOpts<'a> {
    /// Current working directory inside the workspace root. Defaults to the workspace root.
    #[builder(setter(into, strip_option), default)]
    pub cwd: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct DirectoryTerminalOpts<'a> {
    /// If set, override the container's default terminal command and invoke these command arguments instead.
    #[builder(setter(into, strip_option), default)]
    pub cmd: Option<Vec<&'a str>>,
    /// If set, override the default container used for the terminal.
    #[builder(setter(into, strip_option), default)]
    pub container: Option<Id>,
    /// Disable Dagger API access for the executed command. By default, commands can connect to the current Dagger engine.
    #[builder(setter(into, strip_option), default)]
    pub disable_dagger_in_dagger: Option<bool>,
    #[builder(setter(into, strip_option), default)]
    pub experimental_privileged_nesting: Option<bool>,
    /// Execute the command with all root capabilities. This is similar to running a command with "sudo" or executing "docker run" with the "--privileged" flag. Containerization does not provide any security guarantees when using this option. It should only be used when absolutely necessary and only with trusted commands.
    #[builder(setter(into, strip_option), default)]
    pub insecure_root_capabilities: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct DirectoryAsModuleOpts<'a> {
    /// An optional subpath of the directory which contains the module's configuration file.
    /// If not set, the module source code is loaded from the root of the directory.
    #[builder(setter(into, strip_option), default)]
    pub source_root_path: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct DirectoryAsModuleSourceOpts<'a> {
    /// An optional subpath of the directory which contains the module's configuration file.
    /// If not set, the module source code is loaded from the root of the directory.
    #[builder(setter(into, strip_option), default)]
    pub source_root_path: Option<&'a str>,
}
impl IntoID<Id> for Directory {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Directory {
    fn graphql_type() -> &'static str {
        "Directory"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Directory {
    /// A unique identifier for this Directory.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Force evaluation in the engine.
    pub async fn sync(&self) -> Result<Directory, DaggerError> {
        let query = self.selection.select("sync");
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(Directory {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Directory"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// Returns the name of the directory.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// Returns a list of files and directories at the given path.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn entries(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("entries");
        query.execute(self.graphql_client.clone()).await
    }
    /// Returns a list of files and directories at the given path.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn entries_opts<'a>(
        &self,
        opts: DirectoryEntriesOpts<'a>,
    ) -> Result<Vec<String>, DaggerError> {
        let mut query = self.selection.select("entries");
        if let Some(path) = opts.path {
            query = query.arg("path", path);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// Returns a list of files and directories that matche the given pattern.
    ///
    /// # Arguments
    ///
    /// * `pattern` - Pattern to match (e.g., "*.md").
    pub async fn glob(&self, pattern: impl Into<String>) -> Result<Vec<String>, DaggerError> {
        let mut query = self.selection.select("glob");
        query = query.arg("pattern", pattern.into());
        query.execute(self.graphql_client.clone()).await
    }
    /// Searches for content matching the given regular expression or literal string.
    /// Uses Rust regex syntax; escape literal ., [, ], {, }, | with backslashes.
    ///
    /// # Arguments
    ///
    /// * `pattern` - The text to match.
    ///
    /// A pattern matching too much fails the search: more than 2000 results without a limit, or results over about 8 MiB with or without one (see limit).
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn search(
        &self,
        pattern: impl Into<String>,
    ) -> Result<Vec<SearchResult>, DaggerError> {
        let mut query = self.selection.select("search");
        query = query.arg("pattern", pattern.into());
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| SearchResult {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("SearchResult"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Searches for content matching the given regular expression or literal string.
    /// Uses Rust regex syntax; escape literal ., [, ], {, }, | with backslashes.
    ///
    /// # Arguments
    ///
    /// * `pattern` - The text to match.
    ///
    /// A pattern matching too much fails the search: more than 2000 results without a limit, or results over about 8 MiB with or without one (see limit).
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn search_opts<'a>(
        &self,
        pattern: impl Into<String>,
        opts: DirectorySearchOpts<'a>,
    ) -> Result<Vec<SearchResult>, DaggerError> {
        let mut query = self.selection.select("search");
        query = query.arg("pattern", pattern.into());
        if let Some(paths) = opts.paths {
            query = query.arg("paths", paths);
        }
        if let Some(globs) = opts.globs {
            query = query.arg("globs", globs);
        }
        if let Some(literal) = opts.literal {
            query = query.arg("literal", literal);
        }
        if let Some(multiline) = opts.multiline {
            query = query.arg("multiline", multiline);
        }
        if let Some(dotall) = opts.dotall {
            query = query.arg("dotall", dotall);
        }
        if let Some(insensitive) = opts.insensitive {
            query = query.arg("insensitive", insensitive);
        }
        if let Some(skip_ignored) = opts.skip_ignored {
            query = query.arg("skipIgnored", skip_ignored);
        }
        if let Some(skip_hidden) = opts.skip_hidden {
            query = query.arg("skipHidden", skip_hidden);
        }
        if let Some(files_only) = opts.files_only {
            query = query.arg("filesOnly", files_only);
        }
        if let Some(limit) = opts.limit {
            query = query.arg("limit", limit);
        }
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| SearchResult {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("SearchResult"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Return the directory's digest. The format of the digest is not guaranteed to be stable between releases of Dagger. It is guaranteed to be stable between invocations of the same Dagger engine.
    pub async fn digest(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("digest");
        query.execute(self.graphql_client.clone()).await
    }
    /// Retrieve a file at the given path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the file to retrieve (e.g., "README.md").
    pub fn file(&self, path: impl Into<String>) -> File {
        let mut query = self.selection.select("file");
        query = query.arg("path", path.into());
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this directory plus the contents of the given file copied to the given path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the copied file (e.g., "/file.txt").
    /// * `source` - Identifier of the file to copy.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_file(&self, path: impl Into<String>, source: impl IntoID<Id>) -> Directory {
        let mut query = self.selection.select("withFile");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this directory plus the contents of the given file copied to the given path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the copied file (e.g., "/file.txt").
    /// * `source` - Identifier of the file to copy.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_file_opts<'a>(
        &self,
        path: impl Into<String>,
        source: impl IntoID<Id>,
        opts: DirectoryWithFileOpts<'a>,
    ) -> Directory {
        let mut query = self.selection.select("withFile");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(permissions) = opts.permissions {
            query = query.arg("permissions", permissions);
        }
        if let Some(owner) = opts.owner {
            query = query.arg("owner", owner);
        }
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this directory plus the contents of the given files copied to the given path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location where copied files should be placed (e.g., "/src").
    /// * `sources` - Identifiers of the files to copy.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_files(&self, path: impl Into<String>, sources: Vec<Id>) -> Directory {
        let mut query = self.selection.select("withFiles");
        query = query.arg("path", path.into());
        query = query.arg("sources", sources);
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this directory plus the contents of the given files copied to the given path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location where copied files should be placed (e.g., "/src").
    /// * `sources` - Identifiers of the files to copy.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_files_opts(
        &self,
        path: impl Into<String>,
        sources: Vec<Id>,
        opts: DirectoryWithFilesOpts,
    ) -> Directory {
        let mut query = self.selection.select("withFiles");
        query = query.arg("path", path.into());
        query = query.arg("sources", sources);
        if let Some(permissions) = opts.permissions {
            query = query.arg("permissions", permissions);
        }
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a snapshot with a new file added
    ///
    /// # Arguments
    ///
    /// * `path` - Path of the new file. Example: "foo/bar.txt"
    /// * `contents` - Contents of the new file. Example: "Hello world!"
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_new_file(&self, path: impl Into<String>, contents: impl Into<String>) -> Directory {
        let mut query = self.selection.select("withNewFile");
        query = query.arg("path", path.into());
        query = query.arg("contents", contents.into());
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a snapshot with a new file added
    ///
    /// # Arguments
    ///
    /// * `path` - Path of the new file. Example: "foo/bar.txt"
    /// * `contents` - Contents of the new file. Example: "Hello world!"
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_new_file_opts(
        &self,
        path: impl Into<String>,
        contents: impl Into<String>,
        opts: DirectoryWithNewFileOpts,
    ) -> Directory {
        let mut query = self.selection.select("withNewFile");
        query = query.arg("path", path.into());
        query = query.arg("contents", contents.into());
        if let Some(permissions) = opts.permissions {
            query = query.arg("permissions", permissions);
        }
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a snapshot with a file removed
    ///
    /// # Arguments
    ///
    /// * `path` - Path of the file to remove (e.g., "/file.txt").
    pub fn without_file(&self, path: impl Into<String>) -> Directory {
        let mut query = self.selection.select("withoutFile");
        query = query.arg("path", path.into());
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a snapshot with files removed
    ///
    /// # Arguments
    ///
    /// * `paths` - Paths of the files to remove (e.g., ["/file.txt"]).
    pub fn without_files(&self, paths: Vec<impl Into<String>>) -> Directory {
        let mut query = self.selection.select("withoutFiles");
        query = query.arg(
            "paths",
            paths.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// check if a file or directory exists
    ///
    /// # Arguments
    ///
    /// * `path` - Path to check (e.g., "/file.txt").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn exists(&self, path: impl Into<String>) -> Result<bool, DaggerError> {
        let mut query = self.selection.select("exists");
        query = query.arg("path", path.into());
        query.execute(self.graphql_client.clone()).await
    }
    /// check if a file or directory exists
    ///
    /// # Arguments
    ///
    /// * `path` - Path to check (e.g., "/file.txt").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn exists_opts(
        &self,
        path: impl Into<String>,
        opts: DirectoryExistsOpts,
    ) -> Result<bool, DaggerError> {
        let mut query = self.selection.select("exists");
        query = query.arg("path", path.into());
        if let Some(expected_type) = opts.expected_type {
            query = query.arg("expectedType", expected_type);
        }
        if let Some(do_not_follow_symlinks) = opts.do_not_follow_symlinks {
            query = query.arg("doNotFollowSymlinks", do_not_follow_symlinks);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// Return file status
    ///
    /// # Arguments
    ///
    /// * `path` - Path to stat (e.g., "/file.txt").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn stat(&self, path: impl Into<String>) -> Result<Option<Stat>, DaggerError> {
        let mut query = self.selection.select("stat");
        query = query.arg("path", path.into());
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| Stat {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Stat"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// Return file status
    ///
    /// # Arguments
    ///
    /// * `path` - Path to stat (e.g., "/file.txt").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn stat_opts(
        &self,
        path: impl Into<String>,
        opts: DirectoryStatOpts,
    ) -> Result<Option<Stat>, DaggerError> {
        let mut query = self.selection.select("stat");
        query = query.arg("path", path.into());
        if let Some(do_not_follow_symlinks) = opts.do_not_follow_symlinks {
            query = query.arg("doNotFollowSymlinks", do_not_follow_symlinks);
        }
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| Stat {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Stat"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// Retrieves a directory at the given path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the directory to retrieve. Example: "/src"
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn directory(&self, path: impl Into<String>) -> Directory {
        let mut query = self.selection.select("directory");
        query = query.arg("path", path.into());
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves a directory at the given path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the directory to retrieve. Example: "/src"
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn directory_opts(
        &self,
        path: impl Into<String>,
        opts: DirectoryDirectoryOpts,
    ) -> Directory {
        let mut query = self.selection.select("directory");
        query = query.arg("path", path.into());
        if let Some(resolve_broken_symlinks) = opts.resolve_broken_symlinks {
            query = query.arg("resolveBrokenSymlinks", resolve_broken_symlinks);
        }
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a snapshot with a directory added
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the written directory (e.g., "/src/").
    /// * `source` - Identifier of the directory to copy.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_directory(&self, path: impl Into<String>, source: impl IntoID<Id>) -> Directory {
        let mut query = self.selection.select("withDirectory");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a snapshot with a directory added
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the written directory (e.g., "/src/").
    /// * `source` - Identifier of the directory to copy.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_directory_opts<'a>(
        &self,
        path: impl Into<String>,
        source: impl IntoID<Id>,
        opts: DirectoryWithDirectoryOpts<'a>,
    ) -> Directory {
        let mut query = self.selection.select("withDirectory");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(exclude) = opts.exclude {
            query = query.arg("exclude", exclude);
        }
        if let Some(include) = opts.include {
            query = query.arg("include", include);
        }
        if let Some(gitignore) = opts.gitignore {
            query = query.arg("gitignore", gitignore);
        }
        if let Some(owner) = opts.owner {
            query = query.arg("owner", owner);
        }
        if let Some(permissions) = opts.permissions {
            query = query.arg("permissions", permissions);
        }
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a snapshot with some paths included or excluded
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn filter(&self) -> Directory {
        let query = self.selection.select("filter");
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a snapshot with some paths included or excluded
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn filter_opts<'a>(&self, opts: DirectoryFilterOpts<'a>) -> Directory {
        let mut query = self.selection.select("filter");
        if let Some(exclude) = opts.exclude {
            query = query.arg("exclude", exclude);
        }
        if let Some(include) = opts.include {
            query = query.arg("include", include);
        }
        if let Some(gitignore) = opts.gitignore {
            query = query.arg("gitignore", gitignore);
        }
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this directory plus a new directory created at the given path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the directory created (e.g., "/logs").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_new_directory(&self, path: impl Into<String>) -> Directory {
        let mut query = self.selection.select("withNewDirectory");
        query = query.arg("path", path.into());
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this directory plus a new directory created at the given path.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the directory created (e.g., "/logs").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_new_directory_opts(
        &self,
        path: impl Into<String>,
        opts: DirectoryWithNewDirectoryOpts,
    ) -> Directory {
        let mut query = self.selection.select("withNewDirectory");
        query = query.arg("path", path.into());
        if let Some(permissions) = opts.permissions {
            query = query.arg("permissions", permissions);
        }
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a snapshot with a subdirectory removed
    ///
    /// # Arguments
    ///
    /// * `path` - Path of the subdirectory to remove. Example: ".github/workflows"
    pub fn without_directory(&self, path: impl Into<String>) -> Directory {
        let mut query = self.selection.select("withoutDirectory");
        query = query.arg("path", path.into());
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return the difference between this directory and an another directory. The difference is encoded as a directory.
    ///
    /// # Arguments
    ///
    /// * `other` - The directory to compare against
    pub fn diff(&self, other: impl IntoID<Id>) -> Directory {
        let mut query = self.selection.select("diff");
        query = query.arg_lazy(
            "other",
            Box::new(move || {
                let other = other.clone();
                Box::pin(async move { other.into_id().await.unwrap().quote() })
            }),
        );
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Search up the directory tree for a file or directory, and return its path. If no match, return null
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the file or directory to search for
    /// * `start` - The path to start the search from
    pub async fn find_up(
        &self,
        name: impl Into<String>,
        start: impl Into<String>,
    ) -> Result<String, DaggerError> {
        let mut query = self.selection.select("findUp");
        query = query.arg("name", name.into());
        query = query.arg("start", start.into());
        query.execute(self.graphql_client.clone()).await
    }
    /// Return the difference between this directory and another directory, typically an older snapshot.
    /// The difference is encoded as a changeset, which also tracks removed files, and can be applied to other directories.
    ///
    /// # Arguments
    ///
    /// * `from` - The base directory snapshot to compare against
    pub fn changes(&self, from: impl IntoID<Id>) -> Changeset {
        let mut query = self.selection.select("changes");
        query = query.arg_lazy(
            "from",
            Box::new(move || {
                let from = from.clone();
                Box::pin(async move { from.into_id().await.unwrap().quote() })
            }),
        );
        Changeset {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a directory with changes from another directory applied to it.
    ///
    /// # Arguments
    ///
    /// * `changes` - Changes to apply to the directory
    pub fn with_changes(&self, changes: impl IntoID<Id>) -> Directory {
        let mut query = self.selection.select("withChanges");
        query = query.arg_lazy(
            "changes",
            Box::new(move || {
                let changes = changes.clone();
                Box::pin(async move { changes.into_id().await.unwrap().quote() })
            }),
        );
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Writes the contents of the directory to a path on the host.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the copied directory (e.g., "logs/").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn export(&self, path: impl Into<String>) -> Result<String, DaggerError> {
        let mut query = self.selection.select("export");
        query = query.arg("path", path.into());
        query.execute(self.graphql_client.clone()).await
    }
    /// Writes the contents of the directory to a path on the host.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the copied directory (e.g., "logs/").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn export_opts(
        &self,
        path: impl Into<String>,
        opts: DirectoryExportOpts,
    ) -> Result<String, DaggerError> {
        let mut query = self.selection.select("export");
        query = query.arg("path", path.into());
        if let Some(wipe) = opts.wipe {
            query = query.arg("wipe", wipe);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// Use Dockerfile compatibility to build a container from this directory. Only use this function for Dockerfile compatibility. Otherwise use the native Container type directly, it is feature-complete and supports all Dockerfile features.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn docker_build(&self) -> Container {
        let query = self.selection.select("dockerBuild");
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Use Dockerfile compatibility to build a container from this directory. Only use this function for Dockerfile compatibility. Otherwise use the native Container type directly, it is feature-complete and supports all Dockerfile features.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn docker_build_opts<'a>(&self, opts: DirectoryDockerBuildOpts<'a>) -> Container {
        let mut query = self.selection.select("dockerBuild");
        if let Some(dockerfile) = opts.dockerfile {
            query = query.arg("dockerfile", dockerfile);
        }
        if let Some(platform) = opts.platform {
            query = query.arg("platform", platform);
        }
        if let Some(build_args) = opts.build_args {
            query = query.arg("buildArgs", build_args);
        }
        if let Some(target) = opts.target {
            query = query.arg("target", target);
        }
        if let Some(secrets) = opts.secrets {
            query = query.arg("secrets", secrets);
        }
        if let Some(no_init) = opts.no_init {
            query = query.arg("noInit", no_init);
        }
        if let Some(ssh) = opts.ssh {
            query = query.arg("ssh", ssh);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this directory, declared as made for the given platform.
    /// Declare a result whose contents are the same whichever platform made them, such as a Go package compiled for a platform by any platform's Go toolchain. An engine of another platform that makes the same directory for the same platform then finds this one, and the other way around.
    /// The contents are not checked: a declared result that depends on the platform it was made on can be found where it doesn't belong.
    ///
    /// # Arguments
    ///
    /// * `platform` - The platform the directory's contents are for (e.g., "linux/arm64").
    pub fn with_platform(&self, platform: Platform) -> Directory {
        let mut query = self.selection.select("withPlatform");
        query = query.arg("platform", platform);
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this directory with all file/dir timestamps set to the given time.
    ///
    /// # Arguments
    ///
    /// * `timestamp` - Timestamp to set dir/files in.
    ///
    /// Formatted in seconds following Unix epoch (e.g., 1672531199).
    pub fn with_timestamps(&self, timestamp: isize) -> Directory {
        let mut query = self.selection.select("withTimestamps");
        query = query.arg("timestamp", timestamp);
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this directory with the given Git-compatible patch applied.
    ///
    /// # Arguments
    ///
    /// * `patch` - Patch to apply (e.g., "diff --git a/file.txt b/file.txt\nindex 1234567..abcdef8 100644\n--- a/file.txt\n+++ b/file.txt\n@@ -1,1 +1,1 @@\n-Hello\n+World\n").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_patch(&self, patch: impl Into<String>) -> Directory {
        let mut query = self.selection.select("withPatch");
        query = query.arg("patch", patch.into());
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this directory with the given Git-compatible patch applied.
    ///
    /// # Arguments
    ///
    /// * `patch` - Patch to apply (e.g., "diff --git a/file.txt b/file.txt\nindex 1234567..abcdef8 100644\n--- a/file.txt\n+++ b/file.txt\n@@ -1,1 +1,1 @@\n-Hello\n+World\n").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_patch_opts(
        &self,
        patch: impl Into<String>,
        opts: DirectoryWithPatchOpts,
    ) -> Directory {
        let mut query = self.selection.select("withPatch");
        query = query.arg("patch", patch.into());
        if let Some(on_conflict) = opts.on_conflict {
            query = query.arg("onConflict", on_conflict);
        }
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this directory with the given Git-compatible patch file applied.
    ///
    /// # Arguments
    ///
    /// * `patch` - File containing the patch to apply
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_patch_file(&self, patch: impl IntoID<Id>) -> Directory {
        let mut query = self.selection.select("withPatchFile");
        query = query.arg_lazy(
            "patch",
            Box::new(move || {
                let patch = patch.clone();
                Box::pin(async move { patch.into_id().await.unwrap().quote() })
            }),
        );
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves this directory with the given Git-compatible patch file applied.
    ///
    /// # Arguments
    ///
    /// * `patch` - File containing the patch to apply
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_patch_file_opts(
        &self,
        patch: impl IntoID<Id>,
        opts: DirectoryWithPatchFileOpts,
    ) -> Directory {
        let mut query = self.selection.select("withPatchFile");
        query = query.arg_lazy(
            "patch",
            Box::new(move || {
                let patch = patch.clone();
                Box::pin(async move { patch.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(on_conflict) = opts.on_conflict {
            query = query.arg("onConflict", on_conflict);
        }
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Converts this directory to a local git repository
    pub fn as_git(&self) -> GitRepository {
        let query = self.selection.select("asGit");
        GitRepository {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Creates a synthetic workspace from this directory.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn as_workspace(&self) -> Workspace {
        let query = self.selection.select("asWorkspace");
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Creates a synthetic workspace from this directory.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn as_workspace_opts<'a>(&self, opts: DirectoryAsWorkspaceOpts<'a>) -> Workspace {
        let mut query = self.selection.select("asWorkspace");
        if let Some(cwd) = opts.cwd {
            query = query.arg("cwd", cwd);
        }
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Opens an interactive terminal in new container with this directory mounted inside.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn terminal(&self) -> Directory {
        let query = self.selection.select("terminal");
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Opens an interactive terminal in new container with this directory mounted inside.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn terminal_opts<'a>(&self, opts: DirectoryTerminalOpts<'a>) -> Directory {
        let mut query = self.selection.select("terminal");
        if let Some(container) = opts.container {
            query = query.arg("container", container);
        }
        if let Some(cmd) = opts.cmd {
            query = query.arg("cmd", cmd);
        }
        if let Some(disable_dagger_in_dagger) = opts.disable_dagger_in_dagger {
            query = query.arg("disableDaggerInDagger", disable_dagger_in_dagger);
        }
        if let Some(experimental_privileged_nesting) = opts.experimental_privileged_nesting {
            query = query.arg(
                "experimentalPrivilegedNesting",
                experimental_privileged_nesting,
            );
        }
        if let Some(insecure_root_capabilities) = opts.insecure_root_capabilities {
            query = query.arg("insecureRootCapabilities", insecure_root_capabilities);
        }
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a snapshot with a symlink
    ///
    /// # Arguments
    ///
    /// * `target` - Location of the file or directory to link to (e.g., "/existing/file").
    /// * `link_name` - Location where the symbolic link will be created (e.g., "/new-file-link").
    pub fn with_symlink(
        &self,
        target: impl Into<String>,
        link_name: impl Into<String>,
    ) -> Directory {
        let mut query = self.selection.select("withSymlink");
        query = query.arg("target", target.into());
        query = query.arg("linkName", link_name.into());
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Change the owner of the directory contents recursively.
    ///
    /// # Arguments
    ///
    /// * `path` - Path of the directory to change ownership of (e.g., "/").
    /// * `owner` - A user:group to set for the mounted directory and its contents.
    ///
    /// The user and group can either be an ID (1000:1000) or a name (foo:bar).
    ///
    /// If the group is omitted, it defaults to the same as the user.
    pub fn chown(&self, path: impl Into<String>, owner: impl Into<String>) -> Directory {
        let mut query = self.selection.select("chown");
        query = query.arg("path", path.into());
        query = query.arg("owner", owner.into());
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Raise an error.
    ///
    /// # Arguments
    ///
    /// * `err` - Message of the error to raise. If empty, the error will be ignored.
    pub fn with_error(&self, err: impl Into<String>) -> Directory {
        let mut query = self.selection.select("withError");
        query = query.arg("err", err.into());
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Load the directory as a Dagger module source
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn as_module(&self) -> Module {
        let query = self.selection.select("asModule");
        Module {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Load the directory as a Dagger module source
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn as_module_opts<'a>(&self, opts: DirectoryAsModuleOpts<'a>) -> Module {
        let mut query = self.selection.select("asModule");
        if let Some(source_root_path) = opts.source_root_path {
            query = query.arg("sourceRootPath", source_root_path);
        }
        Module {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Load the directory as a Dagger module source
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn as_module_source(&self) -> ModuleSource {
        let query = self.selection.select("asModuleSource");
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Load the directory as a Dagger module source
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn as_module_source_opts<'a>(&self, opts: DirectoryAsModuleSourceOpts<'a>) -> ModuleSource {
        let mut query = self.selection.select("asModuleSource");
        if let Some(source_root_path) = opts.source_root_path {
            query = query.arg("sourceRootPath", source_root_path);
        }
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Exportable for Directory {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
    fn export(
        &self,
        path: impl Into<String>,
    ) -> impl core::future::Future<Output = Result<String, DaggerError>> + Send {
        let mut query = self.selection.select("export");
        query = query.arg("path", path.into());
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
impl Node for Directory {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
impl Syncer for Directory {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
    fn sync(&self) -> impl core::future::Future<Output = Result<Self, DaggerError>> + Send {
        let query = self.selection.select("sync");
        let proc = self.proc.clone();
        let graphql_client = self.graphql_client.clone();
        async move {
            let id: Id = query.execute(graphql_client.clone()).await?;
            Ok(Self {
                proc,
                selection: query
                    .root()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("Directory"),
                graphql_client,
            })
        }
    }
}
#[derive(Clone)]
pub struct Engine {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for Engine {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Engine {
    fn graphql_type() -> &'static str {
        "Engine"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Engine {
    /// A unique identifier for this Engine.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The list of connected client IDs
    pub async fn clients(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("clients");
        query.execute(self.graphql_client.clone()).await
    }
    /// The name of the engine instance.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// The local engine cache state tracked by dagql
    pub fn local_cache(&self) -> EngineCache {
        let query = self.selection.select("localCache");
        EngineCache {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for Engine {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct EngineCache {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct EngineCacheEntrySetOpts<'a> {
    #[builder(setter(into, strip_option), default)]
    pub key: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct EngineCachePruneOpts<'a> {
    /// Override the maximum structural metadata estimate in absolute bytes. Explicit values must be positive; the configured/default value is used when omitted.
    #[builder(setter(into, strip_option), default)]
    pub max_estimated_bytes: Option<isize>,
    /// Override the maximum disk space to keep before pruning (e.g. "200GB" or "80%").
    #[builder(setter(into, strip_option), default)]
    pub max_used_space: Option<&'a str>,
    /// Override the minimum free disk space target during pruning (e.g. "20GB" or "20%").
    #[builder(setter(into, strip_option), default)]
    pub min_free_space: Option<&'a str>,
    /// Override the minimum disk space to retain during pruning (e.g. "500GB" or "10%").
    #[builder(setter(into, strip_option), default)]
    pub reserved_space: Option<&'a str>,
    /// Override the structural metadata estimate to target in absolute bytes. Explicit values must be positive and lower than the resolved maximum; the configured/default value is used when omitted.
    #[builder(setter(into, strip_option), default)]
    pub target_estimated_bytes: Option<isize>,
    /// Override the target disk space to keep after pruning (e.g. "200GB" or "50%").
    #[builder(setter(into, strip_option), default)]
    pub target_space: Option<&'a str>,
    /// Use enabled engine-wide default disk and structural policies. If no default disk policy is enabled, the disk stage falls back to pruning all releasable disk-cache entries. If false, explicit options select stages; with no options, all releasable disk-cache entries are pruned.
    #[builder(setter(into, strip_option), default)]
    pub use_default_policy: Option<bool>,
}
impl IntoID<Id> for EngineCache {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for EngineCache {
    fn graphql_type() -> &'static str {
        "EngineCache"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl EngineCache {
    /// A unique identifier for this EngineCache.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The current set of entries in the cache
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn entry_set(&self) -> EngineCacheEntrySet {
        let query = self.selection.select("entrySet");
        EngineCacheEntrySet {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The current set of entries in the cache
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn entry_set_opts<'a>(&self, opts: EngineCacheEntrySetOpts<'a>) -> EngineCacheEntrySet {
        let mut query = self.selection.select("entrySet");
        if let Some(key) = opts.key {
            query = query.arg("key", key);
        }
        EngineCacheEntrySet {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Prune the cache of releaseable entries
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn prune(&self) -> Result<Void, DaggerError> {
        let query = self.selection.select("prune");
        query.execute(self.graphql_client.clone()).await
    }
    /// Prune the cache of releaseable entries
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn prune_opts<'a>(
        &self,
        opts: EngineCachePruneOpts<'a>,
    ) -> Result<Void, DaggerError> {
        let mut query = self.selection.select("prune");
        if let Some(use_default_policy) = opts.use_default_policy {
            query = query.arg("useDefaultPolicy", use_default_policy);
        }
        if let Some(max_used_space) = opts.max_used_space {
            query = query.arg("maxUsedSpace", max_used_space);
        }
        if let Some(reserved_space) = opts.reserved_space {
            query = query.arg("reservedSpace", reserved_space);
        }
        if let Some(min_free_space) = opts.min_free_space {
            query = query.arg("minFreeSpace", min_free_space);
        }
        if let Some(target_space) = opts.target_space {
            query = query.arg("targetSpace", target_space);
        }
        if let Some(max_estimated_bytes) = opts.max_estimated_bytes {
            query = query.arg("maxEstimatedBytes", max_estimated_bytes);
        }
        if let Some(target_estimated_bytes) = opts.target_estimated_bytes {
            query = query.arg("targetEstimatedBytes", target_estimated_bytes);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// The maximum bytes to keep in the cache without pruning.
    pub async fn max_used_space(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("maxUsedSpace");
        query.execute(self.graphql_client.clone()).await
    }
    /// The target number of bytes to keep when pruning.
    pub async fn target_space(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("targetSpace");
        query.execute(self.graphql_client.clone()).await
    }
    /// The minimum amount of disk space this policy is guaranteed to retain.
    pub async fn reserved_space(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("reservedSpace");
        query.execute(self.graphql_client.clone()).await
    }
    /// The target amount of free disk space the garbage collector will attempt to leave.
    pub async fn min_free_space(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("minFreeSpace");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for EngineCache {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct EngineCacheEntry {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for EngineCacheEntry {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for EngineCacheEntry {
    fn graphql_type() -> &'static str {
        "EngineCacheEntry"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl EngineCacheEntry {
    /// A unique identifier for this EngineCacheEntry.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The description of the cache entry.
    pub async fn description(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("description");
        query.execute(self.graphql_client.clone()).await
    }
    /// The disk space used by the cache entry.
    pub async fn disk_space_bytes(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("diskSpaceBytes");
        query.execute(self.graphql_client.clone()).await
    }
    /// The time the cache entry was created, in Unix nanoseconds.
    pub async fn created_time_unix_nano(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("createdTimeUnixNano");
        query.execute(self.graphql_client.clone()).await
    }
    /// The most recent time the cache entry was used, in Unix nanoseconds.
    pub async fn most_recent_use_time_unix_nano(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("mostRecentUseTimeUnixNano");
        query.execute(self.graphql_client.clone()).await
    }
    /// Whether the cache entry is actively being used.
    pub async fn actively_used(&self) -> Result<bool, DaggerError> {
        let query = self.selection.select("activelyUsed");
        query.execute(self.graphql_client.clone()).await
    }
    /// The type of the cache record (e.g. regular, internal, frontend, source.local, source.git.checkout, exec.cachemount).
    pub async fn record_type(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("recordType");
        query.execute(self.graphql_client.clone()).await
    }
    /// The storage record types represented by this cache entry.
    pub async fn record_types(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("recordTypes");
        query.execute(self.graphql_client.clone()).await
    }
    /// The DagQL call that produced this cache entry.
    pub async fn dagql_call(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("dagqlCall");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for EngineCacheEntry {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct EngineCacheEntrySet {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for EngineCacheEntrySet {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for EngineCacheEntrySet {
    fn graphql_type() -> &'static str {
        "EngineCacheEntrySet"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl EngineCacheEntrySet {
    /// A unique identifier for this EngineCacheEntrySet.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The list of individual cache entries in the set
    pub async fn entries(&self) -> Result<Vec<EngineCacheEntry>, DaggerError> {
        let query = self.selection.select("entries");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| EngineCacheEntry {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("EngineCacheEntry"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// The number of cache entries in this set.
    pub async fn entry_count(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("entryCount");
        query.execute(self.graphql_client.clone()).await
    }
    /// The total disk space used by the cache entries in this set.
    pub async fn disk_space_bytes(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("diskSpaceBytes");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for EngineCacheEntrySet {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct EnumTypeDef {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for EnumTypeDef {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for EnumTypeDef {
    fn graphql_type() -> &'static str {
        "EnumTypeDef"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl EnumTypeDef {
    /// A unique identifier for this EnumTypeDef.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The members of the enum.
    pub async fn values(&self) -> Result<Vec<EnumValueTypeDef>, DaggerError> {
        let query = self.selection.select("values");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| EnumValueTypeDef {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("EnumValueTypeDef"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// The members of the enum.
    pub async fn members(&self) -> Result<Vec<EnumValueTypeDef>, DaggerError> {
        let query = self.selection.select("members");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| EnumValueTypeDef {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("EnumValueTypeDef"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// The name of the enum.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// A doc string for the enum, if any.
    pub async fn description(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("description");
        query.execute(self.graphql_client.clone()).await
    }
    /// The location of this enum declaration.
    pub async fn source_map(&self) -> Result<Option<SourceMap>, DaggerError> {
        let query = self.selection.select("sourceMap");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| SourceMap {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("SourceMap"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// If this EnumTypeDef is associated with a Module, the name of the module. Unset otherwise.
    pub async fn source_module_name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("sourceModuleName");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for EnumTypeDef {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct EnumValueTypeDef {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for EnumValueTypeDef {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for EnumValueTypeDef {
    fn graphql_type() -> &'static str {
        "EnumValueTypeDef"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl EnumValueTypeDef {
    /// A unique identifier for this EnumValueTypeDef.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The name of the enum member.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// The value of the enum member
    pub async fn value(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("value");
        query.execute(self.graphql_client.clone()).await
    }
    /// A doc string for the enum member, if any.
    pub async fn description(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("description");
        query.execute(self.graphql_client.clone()).await
    }
    /// The location of this enum member declaration.
    pub async fn source_map(&self) -> Result<Option<SourceMap>, DaggerError> {
        let query = self.selection.select("sourceMap");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| SourceMap {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("SourceMap"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// The reason this enum member is deprecated, if any.
    pub async fn deprecated(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("deprecated");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for EnumValueTypeDef {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct EnvFile {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct EnvFileVariablesOpts {
    /// Return values exactly as written to the file. No quote removal or variable expansion
    #[builder(setter(into, strip_option), default)]
    pub raw: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct EnvFileGetOpts {
    /// Return the value exactly as written to the file. No quote removal or variable expansion
    #[builder(setter(into, strip_option), default)]
    pub raw: Option<bool>,
}
impl IntoID<Id> for EnvFile {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for EnvFile {
    fn graphql_type() -> &'static str {
        "EnvFile"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl EnvFile {
    /// A unique identifier for this EnvFile.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Return all variables
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn variables(&self) -> Result<Vec<EnvVariable>, DaggerError> {
        let query = self.selection.select("variables");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| EnvVariable {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("EnvVariable"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Return all variables
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn variables_opts(
        &self,
        opts: EnvFileVariablesOpts,
    ) -> Result<Vec<EnvVariable>, DaggerError> {
        let mut query = self.selection.select("variables");
        if let Some(raw) = opts.raw {
            query = query.arg("raw", raw);
        }
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| EnvVariable {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("EnvVariable"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Add a variable
    ///
    /// # Arguments
    ///
    /// * `name` - Variable name
    /// * `value` - Variable value
    pub fn with_variable(&self, name: impl Into<String>, value: impl Into<String>) -> EnvFile {
        let mut query = self.selection.select("withVariable");
        query = query.arg("name", name.into());
        query = query.arg("value", value.into());
        EnvFile {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Remove all occurrences of the named variable
    ///
    /// # Arguments
    ///
    /// * `name` - Variable name
    pub fn without_variable(&self, name: impl Into<String>) -> EnvFile {
        let mut query = self.selection.select("withoutVariable");
        query = query.arg("name", name.into());
        EnvFile {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Lookup a variable (last occurrence wins) and return its value, or an empty string
    ///
    /// # Arguments
    ///
    /// * `name` - Variable name
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn get(&self, name: impl Into<String>) -> Result<String, DaggerError> {
        let mut query = self.selection.select("get");
        query = query.arg("name", name.into());
        query.execute(self.graphql_client.clone()).await
    }
    /// Lookup a variable (last occurrence wins) and return its value, or an empty string
    ///
    /// # Arguments
    ///
    /// * `name` - Variable name
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn get_opts(
        &self,
        name: impl Into<String>,
        opts: EnvFileGetOpts,
    ) -> Result<String, DaggerError> {
        let mut query = self.selection.select("get");
        query = query.arg("name", name.into());
        if let Some(raw) = opts.raw {
            query = query.arg("raw", raw);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// Check if a variable exists
    ///
    /// # Arguments
    ///
    /// * `name` - Variable name
    pub async fn exists(&self, name: impl Into<String>) -> Result<bool, DaggerError> {
        let mut query = self.selection.select("exists");
        query = query.arg("name", name.into());
        query.execute(self.graphql_client.clone()).await
    }
    /// Return as a file
    pub fn as_file(&self) -> File {
        let query = self.selection.select("asFile");
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Filters variables by prefix and removes the pref from keys. Variables without the prefix are excluded. For example, with the prefix "MY_APP_" and variables: MY_APP_TOKEN=topsecret MY_APP_NAME=hello FOO=bar the resulting environment will contain: TOKEN=topsecret NAME=hello
    ///
    /// # Arguments
    ///
    /// * `prefix` - The prefix to filter by
    pub fn namespace(&self, prefix: impl Into<String>) -> EnvFile {
        let mut query = self.selection.select("namespace");
        query = query.arg("prefix", prefix.into());
        EnvFile {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for EnvFile {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct EnvVariable {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for EnvVariable {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for EnvVariable {
    fn graphql_type() -> &'static str {
        "EnvVariable"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl EnvVariable {
    /// A unique identifier for this EnvVariable.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The environment variable name.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// The environment variable value.
    pub async fn value(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("value");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for EnvVariable {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Error {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for Error {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Error {
    fn graphql_type() -> &'static str {
        "Error"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Error {
    /// A unique identifier for this Error.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Add a value to the error.
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the value.
    /// * `value` - The value to store on the error.
    pub fn with_value(&self, name: impl Into<String>, value: Json) -> Error {
        let mut query = self.selection.select("withValue");
        query = query.arg("name", name.into());
        query = query.arg("value", value);
        Error {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// A description of the error.
    pub async fn message(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("message");
        query.execute(self.graphql_client.clone()).await
    }
    /// The extensions of the error.
    pub async fn values(&self) -> Result<Vec<ErrorValue>, DaggerError> {
        let query = self.selection.select("values");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| ErrorValue {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("ErrorValue"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
}
impl Node for Error {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct ErrorValue {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for ErrorValue {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for ErrorValue {
    fn graphql_type() -> &'static str {
        "ErrorValue"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl ErrorValue {
    /// A unique identifier for this ErrorValue.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The name of the value.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// The value.
    pub async fn value(&self) -> Result<Json, DaggerError> {
        let query = self.selection.select("value");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for ErrorValue {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Expertise {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for Expertise {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Expertise {
    fn graphql_type() -> &'static str {
        "Expertise"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Expertise {
    /// A unique identifier for this Expertise.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The artifact this expertise runs. Look it up again by URI to pick up module changes.
    pub fn artifact(&self) -> Artifact {
        let query = self.selection.select("artifact");
        Artifact {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The function's name.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// The function's description.
    pub async fn description(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("description");
        query.execute(self.graphql_client.clone()).await
    }
    /// The function's path within its module.
    pub async fn path(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("path");
        query.execute(self.graphql_client.clone()).await
    }
    /// The module that defines the function.
    pub fn original_module(&self) -> Module {
        let query = self.selection.select("originalModule");
        Module {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for Expertise {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct FieldTypeDef {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for FieldTypeDef {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for FieldTypeDef {
    fn graphql_type() -> &'static str {
        "FieldTypeDef"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl FieldTypeDef {
    /// A unique identifier for this FieldTypeDef.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The type of the field.
    pub fn type_def(&self) -> TypeDef {
        let query = self.selection.select("typeDef");
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The name of the field in lowerCamelCase format.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// A doc string for the field, if any.
    pub async fn description(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("description");
        query.execute(self.graphql_client.clone()).await
    }
    /// The location of this field declaration.
    pub async fn source_map(&self) -> Result<Option<SourceMap>, DaggerError> {
        let query = self.selection.select("sourceMap");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| SourceMap {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("SourceMap"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// The reason this enum member is deprecated, if any.
    pub async fn deprecated(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("deprecated");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for FieldTypeDef {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct File {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct FileSyncOpts {
    /// Also key the file by its content, so that what consumes it is cached across any two recipes that produce the same file. This hashes the file unless it already has a content key.
    #[builder(setter(into, strip_option), default)]
    pub key_by_content: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct FileContentsOpts {
    /// Maximum number of lines to read
    #[builder(setter(into, strip_option), default)]
    pub limit_lines: Option<isize>,
    /// Start reading after this line
    #[builder(setter(into, strip_option), default)]
    pub offset_lines: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct FileDigestOpts {
    /// If true, exclude metadata from the digest.
    #[builder(setter(into, strip_option), default)]
    pub exclude_metadata: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct FileSearchOpts<'a> {
    /// Allow the . pattern to match newlines in multiline mode.
    #[builder(setter(into, strip_option), default)]
    pub dotall: Option<bool>,
    /// Only return matching files, not lines and content
    #[builder(setter(into, strip_option), default)]
    pub files_only: Option<bool>,
    #[builder(setter(into, strip_option), default)]
    pub globs: Option<Vec<&'a str>>,
    /// Enable case-insensitive matching.
    #[builder(setter(into, strip_option), default)]
    pub insensitive: Option<bool>,
    /// Limit the number of results to return.
    /// Without a limit, a search matching more than 2000 results fails; a limit replaces that cap, truncating the results instead. Either way, a search whose results (paths, matched lines and submatches) exceed about 8 MiB fails.
    #[builder(setter(into, strip_option), default)]
    pub limit: Option<isize>,
    /// Interpret the pattern as a literal string instead of a regular expression.
    #[builder(setter(into, strip_option), default)]
    pub literal: Option<bool>,
    /// Enable searching across multiple lines.
    #[builder(setter(into, strip_option), default)]
    pub multiline: Option<bool>,
    #[builder(setter(into, strip_option), default)]
    pub paths: Option<Vec<&'a str>>,
    /// Skip hidden files (files starting with .).
    #[builder(setter(into, strip_option), default)]
    pub skip_hidden: Option<bool>,
    /// Honor .gitignore, .ignore, and .rgignore files.
    #[builder(setter(into, strip_option), default)]
    pub skip_ignored: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct FileWithReplacedOpts {
    /// Replace all occurrences of the pattern.
    #[builder(setter(into, strip_option), default)]
    pub all: Option<bool>,
    /// Replace the first match starting from the specified line.
    #[builder(setter(into, strip_option), default)]
    pub first_from: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct FileExportOpts {
    /// If allowParentDirPath is true, the path argument can be a directory path, in which case the file will be created in that directory.
    #[builder(setter(into, strip_option), default)]
    pub allow_parent_dir_path: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct FileExtractOpts<'a> {
    /// If set, entries matching one of these glob patterns, or in a directory that does, are not extracted (e.g., ["**/testdata", "**/*_test.go"]).
    /// Patterns match entry paths after stripComponents is applied.
    #[builder(setter(into, strip_option), default)]
    pub exclude: Option<Vec<&'a str>>,
    /// If set, only entries matching one of these glob patterns, or in a directory that does, are extracted (e.g., ["src/", "*.go"]).
    /// Patterns match entry paths after stripComponents is applied.
    #[builder(setter(into, strip_option), default)]
    pub include: Option<Vec<&'a str>>,
    /// Remove this many leading elements from each entry's path, as tar --strip-components does.
    /// Entries with no more elements than this are skipped.
    #[builder(setter(into, strip_option), default)]
    pub strip_components: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct FileAsEnvFileOpts {
    /// Replace "${VAR}" or "$VAR" with the value of other vars
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
}
impl IntoID<Id> for File {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for File {
    fn graphql_type() -> &'static str {
        "File"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl File {
    /// A unique identifier for this File.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Force evaluation in the engine.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn sync(&self) -> Result<File, DaggerError> {
        let query = self.selection.select("sync");
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(File {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("File"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// Force evaluation in the engine.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn sync_opts(&self, opts: FileSyncOpts) -> Result<File, DaggerError> {
        let mut query = self.selection.select("sync");
        if let Some(key_by_content) = opts.key_by_content {
            query = query.arg("keyByContent", key_by_content);
        }
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(File {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("File"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// Retrieves the contents of the file.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn contents(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("contents");
        query.execute(self.graphql_client.clone()).await
    }
    /// Retrieves the contents of the file.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn contents_opts(&self, opts: FileContentsOpts) -> Result<String, DaggerError> {
        let mut query = self.selection.select("contents");
        if let Some(offset_lines) = opts.offset_lines {
            query = query.arg("offsetLines", offset_lines);
        }
        if let Some(limit_lines) = opts.limit_lines {
            query = query.arg("limitLines", limit_lines);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// Retrieves the size of the file, in bytes.
    pub async fn size(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("size");
        query.execute(self.graphql_client.clone()).await
    }
    /// Retrieves the name of the file.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// Return file status
    pub async fn stat(&self) -> Result<Option<Stat>, DaggerError> {
        let query = self.selection.select("stat");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| Stat {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Stat"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// Return the file's digest. The format of the digest is not guaranteed to be stable between releases of Dagger. It is guaranteed to be stable between invocations of the same Dagger engine.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn digest(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("digest");
        query.execute(self.graphql_client.clone()).await
    }
    /// Return the file's digest. The format of the digest is not guaranteed to be stable between releases of Dagger. It is guaranteed to be stable between invocations of the same Dagger engine.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn digest_opts(&self, opts: FileDigestOpts) -> Result<String, DaggerError> {
        let mut query = self.selection.select("digest");
        if let Some(exclude_metadata) = opts.exclude_metadata {
            query = query.arg("excludeMetadata", exclude_metadata);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// Retrieves this file with its name set to the given name.
    ///
    /// # Arguments
    ///
    /// * `name` - Name to set file to.
    pub fn with_name(&self, name: impl Into<String>) -> File {
        let mut query = self.selection.select("withName");
        query = query.arg("name", name.into());
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Searches for content matching the given regular expression or literal string.
    /// Uses Rust regex syntax; escape literal ., [, ], {, }, | with backslashes.
    ///
    /// # Arguments
    ///
    /// * `pattern` - The text to match.
    ///
    /// A pattern matching too much fails the search: more than 2000 results without a limit, or results over about 8 MiB with or without one (see limit).
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn search(
        &self,
        pattern: impl Into<String>,
    ) -> Result<Vec<SearchResult>, DaggerError> {
        let mut query = self.selection.select("search");
        query = query.arg("pattern", pattern.into());
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| SearchResult {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("SearchResult"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Searches for content matching the given regular expression or literal string.
    /// Uses Rust regex syntax; escape literal ., [, ], {, }, | with backslashes.
    ///
    /// # Arguments
    ///
    /// * `pattern` - The text to match.
    ///
    /// A pattern matching too much fails the search: more than 2000 results without a limit, or results over about 8 MiB with or without one (see limit).
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn search_opts<'a>(
        &self,
        pattern: impl Into<String>,
        opts: FileSearchOpts<'a>,
    ) -> Result<Vec<SearchResult>, DaggerError> {
        let mut query = self.selection.select("search");
        query = query.arg("pattern", pattern.into());
        if let Some(literal) = opts.literal {
            query = query.arg("literal", literal);
        }
        if let Some(multiline) = opts.multiline {
            query = query.arg("multiline", multiline);
        }
        if let Some(dotall) = opts.dotall {
            query = query.arg("dotall", dotall);
        }
        if let Some(insensitive) = opts.insensitive {
            query = query.arg("insensitive", insensitive);
        }
        if let Some(skip_ignored) = opts.skip_ignored {
            query = query.arg("skipIgnored", skip_ignored);
        }
        if let Some(skip_hidden) = opts.skip_hidden {
            query = query.arg("skipHidden", skip_hidden);
        }
        if let Some(files_only) = opts.files_only {
            query = query.arg("filesOnly", files_only);
        }
        if let Some(limit) = opts.limit {
            query = query.arg("limit", limit);
        }
        if let Some(paths) = opts.paths {
            query = query.arg("paths", paths);
        }
        if let Some(globs) = opts.globs {
            query = query.arg("globs", globs);
        }
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| SearchResult {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("SearchResult"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Retrieves the file with content replaced with the given text.
    /// If 'all' is true, all occurrences of the pattern will be replaced.
    /// If 'firstAfter' is specified, only the first match starting at the specified line will be replaced.
    /// If neither are specified, and there are multiple matches for the pattern, this will error.
    /// If there are no matches for the pattern, this will error.
    ///
    /// # Arguments
    ///
    /// * `search` - The text to match.
    /// * `replacement` - The text to match.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_replaced(&self, search: impl Into<String>, replacement: impl Into<String>) -> File {
        let mut query = self.selection.select("withReplaced");
        query = query.arg("search", search.into());
        query = query.arg("replacement", replacement.into());
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves the file with content replaced with the given text.
    /// If 'all' is true, all occurrences of the pattern will be replaced.
    /// If 'firstAfter' is specified, only the first match starting at the specified line will be replaced.
    /// If neither are specified, and there are multiple matches for the pattern, this will error.
    /// If there are no matches for the pattern, this will error.
    ///
    /// # Arguments
    ///
    /// * `search` - The text to match.
    /// * `replacement` - The text to match.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_replaced_opts(
        &self,
        search: impl Into<String>,
        replacement: impl Into<String>,
        opts: FileWithReplacedOpts,
    ) -> File {
        let mut query = self.selection.select("withReplaced");
        query = query.arg("search", search.into());
        query = query.arg("replacement", replacement.into());
        if let Some(all) = opts.all {
            query = query.arg("all", all);
        }
        if let Some(first_from) = opts.first_from {
            query = query.arg("firstFrom", first_from);
        }
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Writes the file to a file path on the host.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the written directory (e.g., "output.txt").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn export(&self, path: impl Into<String>) -> Result<String, DaggerError> {
        let mut query = self.selection.select("export");
        query = query.arg("path", path.into());
        query.execute(self.graphql_client.clone()).await
    }
    /// Writes the file to a file path on the host.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the written directory (e.g., "output.txt").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn export_opts(
        &self,
        path: impl Into<String>,
        opts: FileExportOpts,
    ) -> Result<String, DaggerError> {
        let mut query = self.selection.select("export");
        query = query.arg("path", path.into());
        if let Some(allow_parent_dir_path) = opts.allow_parent_dir_path {
            query = query.arg("allowParentDirPath", allow_parent_dir_path);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// Retrieves this file with its created/modified timestamps set to the given time.
    ///
    /// # Arguments
    ///
    /// * `timestamp` - Timestamp to set dir/files in.
    ///
    /// Formatted in seconds following Unix epoch (e.g., 1672531199).
    pub fn with_timestamps(&self, timestamp: isize) -> File {
        let mut query = self.selection.select("withTimestamps");
        query = query.arg("timestamp", timestamp);
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Change the owner of the file recursively.
    ///
    /// # Arguments
    ///
    /// * `owner` - A user:group to set for the file.
    ///
    /// The user and group can either be an ID (1000:1000) or a name (foo:bar).
    ///
    /// If the group is omitted, it defaults to the same as the user.
    pub fn chown(&self, owner: impl Into<String>) -> File {
        let mut query = self.selection.select("chown");
        query = query.arg("owner", owner.into());
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Interpret this file as a Git bundle by lazily parsing its header.
    pub fn as_git_bundle(&self) -> GitBundle {
        let query = self.selection.select("asGitBundle");
        GitBundle {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Parse the file contents as JSON.
    pub fn as_json(&self) -> JsonValue {
        let query = self.selection.select("asJson");
        JsonValue {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Extracts this archive file into a directory.
    /// The format is detected from the file's contents: zip, or tar, either uncompressed or compressed with gzip, bzip2, xz or zstd.
    /// An entry whose path would leave the directory is an error.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn extract(&self) -> Directory {
        let query = self.selection.select("extract");
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Extracts this archive file into a directory.
    /// The format is detected from the file's contents: zip, or tar, either uncompressed or compressed with gzip, bzip2, xz or zstd.
    /// An entry whose path would leave the directory is an error.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn extract_opts<'a>(&self, opts: FileExtractOpts<'a>) -> Directory {
        let mut query = self.selection.select("extract");
        if let Some(strip_components) = opts.strip_components {
            query = query.arg("stripComponents", strip_components);
        }
        if let Some(include) = opts.include {
            query = query.arg("include", include);
        }
        if let Some(exclude) = opts.exclude {
            query = query.arg("exclude", exclude);
        }
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Parse as an env file
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn as_env_file(&self) -> EnvFile {
        let query = self.selection.select("asEnvFile");
        EnvFile {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Parse as an env file
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn as_env_file_opts(&self, opts: FileAsEnvFileOpts) -> EnvFile {
        let mut query = self.selection.select("asEnvFile");
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        EnvFile {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Exportable for File {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
    fn export(
        &self,
        path: impl Into<String>,
    ) -> impl core::future::Future<Output = Result<String, DaggerError>> + Send {
        let mut query = self.selection.select("export");
        query = query.arg("path", path.into());
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
impl Node for File {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
impl Syncer for File {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
    fn sync(&self) -> impl core::future::Future<Output = Result<Self, DaggerError>> + Send {
        let query = self.selection.select("sync");
        let proc = self.proc.clone();
        let graphql_client = self.graphql_client.clone();
        async move {
            let id: Id = query.execute(graphql_client.clone()).await?;
            Ok(Self {
                proc,
                selection: query
                    .root()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("File"),
                graphql_client,
            })
        }
    }
}
#[derive(Clone)]
pub struct Function {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct FunctionWithDeprecatedOpts<'a> {
    /// Reason or migration path describing the deprecation.
    #[builder(setter(into, strip_option), default)]
    pub reason: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct FunctionWithArgOpts<'a> {
    #[builder(setter(into, strip_option), default)]
    pub default_address: Option<&'a str>,
    /// If the argument is a Directory or File type, default to load path from context directory, relative to root directory.
    #[builder(setter(into, strip_option), default)]
    pub default_path: Option<&'a str>,
    /// A default value to use for this argument if not explicitly set by the caller, if any
    #[builder(setter(into, strip_option), default)]
    pub default_value: Option<Json>,
    /// If deprecated, the reason or migration path.
    #[builder(setter(into, strip_option), default)]
    pub deprecated: Option<&'a str>,
    /// A doc string for the argument, if any
    #[builder(setter(into, strip_option), default)]
    pub description: Option<&'a str>,
    /// Patterns to ignore when loading the contextual argument value.
    #[builder(setter(into, strip_option), default)]
    pub ignore: Option<Vec<&'a str>>,
    /// The source map for the argument definition.
    #[builder(setter(into, strip_option), default)]
    pub source_map: Option<Id>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct FunctionWithCachePolicyOpts<'a> {
    /// The TTL for the cache policy, if applicable. Provided as a duration string, e.g. "5m", "1h30s".
    #[builder(setter(into, strip_option), default)]
    pub time_to_live: Option<&'a str>,
}
impl IntoID<Id> for Function {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Function {
    fn graphql_type() -> &'static str {
        "Function"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Function {
    /// A unique identifier for this Function.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Returns the function with the given doc string.
    ///
    /// # Arguments
    ///
    /// * `description` - The doc string to set.
    pub fn with_description(&self, description: impl Into<String>) -> Function {
        let mut query = self.selection.select("withDescription");
        query = query.arg("description", description.into());
        Function {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns the function with the provided deprecation reason.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_deprecated(&self) -> Function {
        let query = self.selection.select("withDeprecated");
        Function {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns the function with the provided deprecation reason.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_deprecated_opts<'a>(&self, opts: FunctionWithDeprecatedOpts<'a>) -> Function {
        let mut query = self.selection.select("withDeprecated");
        if let Some(reason) = opts.reason {
            query = query.arg("reason", reason);
        }
        Function {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns the function with a flag indicating it's a check.
    pub fn with_check(&self) -> Function {
        let query = self.selection.select("withCheck");
        Function {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns the function with a flag indicating it's a generator.
    pub fn with_generator(&self) -> Function {
        let query = self.selection.select("withGenerator");
        Function {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns the function with a flag indicating it returns a service for dagger up.
    pub fn with_up(&self) -> Function {
        let query = self.selection.select("withUp");
        Function {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns the function with a flag indicating it is a source of expertise.
    pub fn with_agent(&self) -> Function {
        let query = self.selection.select("withAgent");
        Function {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns the function with the given source map.
    ///
    /// # Arguments
    ///
    /// * `source_map` - The source map for the function definition.
    pub fn with_source_map(&self, source_map: impl IntoID<Id>) -> Function {
        let mut query = self.selection.select("withSourceMap");
        query = query.arg_lazy(
            "sourceMap",
            Box::new(move || {
                let source_map = source_map.clone();
                Box::pin(async move { source_map.into_id().await.unwrap().quote() })
            }),
        );
        Function {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns the function with the provided argument
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the argument
    /// * `type_def` - The type of the argument
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_arg(&self, name: impl Into<String>, type_def: impl IntoID<Id>) -> Function {
        let mut query = self.selection.select("withArg");
        query = query.arg("name", name.into());
        query = query.arg_lazy(
            "typeDef",
            Box::new(move || {
                let type_def = type_def.clone();
                Box::pin(async move { type_def.into_id().await.unwrap().quote() })
            }),
        );
        Function {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns the function with the provided argument
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the argument
    /// * `type_def` - The type of the argument
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_arg_opts<'a>(
        &self,
        name: impl Into<String>,
        type_def: impl IntoID<Id>,
        opts: FunctionWithArgOpts<'a>,
    ) -> Function {
        let mut query = self.selection.select("withArg");
        query = query.arg("name", name.into());
        query = query.arg_lazy(
            "typeDef",
            Box::new(move || {
                let type_def = type_def.clone();
                Box::pin(async move { type_def.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(description) = opts.description {
            query = query.arg("description", description);
        }
        if let Some(default_value) = opts.default_value {
            query = query.arg("defaultValue", default_value);
        }
        if let Some(default_path) = opts.default_path {
            query = query.arg("defaultPath", default_path);
        }
        if let Some(ignore) = opts.ignore {
            query = query.arg("ignore", ignore);
        }
        if let Some(source_map) = opts.source_map {
            query = query.arg("sourceMap", source_map);
        }
        if let Some(deprecated) = opts.deprecated {
            query = query.arg("deprecated", deprecated);
        }
        if let Some(default_address) = opts.default_address {
            query = query.arg("defaultAddress", default_address);
        }
        Function {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns the function updated to use the provided cache policy.
    ///
    /// # Arguments
    ///
    /// * `policy` - The cache policy to use.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_cache_policy(&self, policy: FunctionCachePolicy) -> Function {
        let mut query = self.selection.select("withCachePolicy");
        query = query.arg("policy", policy);
        Function {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns the function updated to use the provided cache policy.
    ///
    /// # Arguments
    ///
    /// * `policy` - The cache policy to use.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_cache_policy_opts<'a>(
        &self,
        policy: FunctionCachePolicy,
        opts: FunctionWithCachePolicyOpts<'a>,
    ) -> Function {
        let mut query = self.selection.select("withCachePolicy");
        query = query.arg("policy", policy);
        if let Some(time_to_live) = opts.time_to_live {
            query = query.arg("timeToLive", time_to_live);
        }
        Function {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The name of the function.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// A doc string for the function, if any.
    pub async fn description(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("description");
        query.execute(self.graphql_client.clone()).await
    }
    /// The reason this function is deprecated, if any.
    pub async fn deprecated(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("deprecated");
        query.execute(self.graphql_client.clone()).await
    }
    /// The location of this function declaration.
    pub async fn source_map(&self) -> Result<Option<SourceMap>, DaggerError> {
        let query = self.selection.select("sourceMap");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| SourceMap {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("SourceMap"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// If this function is provided by a module, the name of the module. Unset otherwise.
    pub async fn source_module_name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("sourceModuleName");
        query.execute(self.graphql_client.clone()).await
    }
    /// Arguments accepted by the function, if any.
    pub async fn args(&self) -> Result<Vec<FunctionArg>, DaggerError> {
        let query = self.selection.select("args");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| FunctionArg {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("FunctionArg"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// The type returned by the function.
    pub fn return_type(&self) -> TypeDef {
        let query = self.selection.select("returnType");
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for Function {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct FunctionArg {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for FunctionArg {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for FunctionArg {
    fn graphql_type() -> &'static str {
        "FunctionArg"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl FunctionArg {
    /// A unique identifier for this FunctionArg.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The name of the argument in lowerCamelCase format.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// A doc string for the argument, if any.
    pub async fn description(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("description");
        query.execute(self.graphql_client.clone()).await
    }
    /// The location of this arg declaration.
    pub async fn source_map(&self) -> Result<Option<SourceMap>, DaggerError> {
        let query = self.selection.select("sourceMap");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| SourceMap {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("SourceMap"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// A default value to use for this argument when not explicitly set by the caller, if any.
    pub async fn default_value(&self) -> Result<Json, DaggerError> {
        let query = self.selection.select("defaultValue");
        query.execute(self.graphql_client.clone()).await
    }
    /// Only applies to arguments of type File or Directory. If the argument is not set, load it from the given path in the context directory
    pub async fn default_path(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("defaultPath");
        query.execute(self.graphql_client.clone()).await
    }
    /// Only applies to arguments of type Container. If the argument is not set, load it from the given address (e.g. alpine:latest)
    pub async fn default_address(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("defaultAddress");
        query.execute(self.graphql_client.clone()).await
    }
    /// Only applies to arguments of type Directory. The ignore patterns are applied to the input directory, and matching entries are filtered out, in a cache-efficient manner.
    pub async fn ignore(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("ignore");
        query.execute(self.graphql_client.clone()).await
    }
    /// The reason this function is deprecated, if any.
    pub async fn deprecated(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("deprecated");
        query.execute(self.graphql_client.clone()).await
    }
    /// The type of the argument.
    pub fn type_def(&self) -> TypeDef {
        let query = self.selection.select("typeDef");
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for FunctionArg {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct FunctionCall {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for FunctionCall {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for FunctionCall {
    fn graphql_type() -> &'static str {
        "FunctionCall"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl FunctionCall {
    /// A unique identifier for this FunctionCall.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Set the return value of the function call to the provided value.
    ///
    /// # Arguments
    ///
    /// * `value` - JSON serialization of the return value.
    pub async fn return_value(&self, value: Json) -> Result<Void, DaggerError> {
        let mut query = self.selection.select("returnValue");
        query = query.arg("value", value);
        query.execute(self.graphql_client.clone()).await
    }
    /// Return an error from the function.
    ///
    /// # Arguments
    ///
    /// * `error` - The error to return.
    pub async fn return_error(&self, error: impl IntoID<Id>) -> Result<Void, DaggerError> {
        let mut query = self.selection.select("returnError");
        query = query.arg_lazy(
            "error",
            Box::new(move || {
                let error = error.clone();
                Box::pin(async move { error.into_id().await.unwrap().quote() })
            }),
        );
        query.execute(self.graphql_client.clone()).await
    }
    /// The name of the function being called.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// The name of the parent object of the function being called. If the function is top-level to the module, this is the name of the module.
    pub async fn parent_name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("parentName");
        query.execute(self.graphql_client.clone()).await
    }
    /// The value of the parent object of the function being called. If the function is top-level to the module, this is always an empty object.
    pub async fn parent(&self) -> Result<Json, DaggerError> {
        let query = self.selection.select("parent");
        query.execute(self.graphql_client.clone()).await
    }
    /// The argument values the function is being invoked with.
    pub async fn input_args(&self) -> Result<Vec<FunctionCallArgValue>, DaggerError> {
        let query = self.selection.select("inputArgs");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| FunctionCallArgValue {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("FunctionCallArgValue"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
}
impl Node for FunctionCall {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct FunctionCallArgValue {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for FunctionCallArgValue {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for FunctionCallArgValue {
    fn graphql_type() -> &'static str {
        "FunctionCallArgValue"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl FunctionCallArgValue {
    /// A unique identifier for this FunctionCallArgValue.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The name of the argument.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// The value of the argument represented as a JSON serialized string.
    pub async fn value(&self) -> Result<Json, DaggerError> {
        let query = self.selection.select("value");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for FunctionCallArgValue {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct GeneratedCode {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for GeneratedCode {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for GeneratedCode {
    fn graphql_type() -> &'static str {
        "GeneratedCode"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl GeneratedCode {
    /// A unique identifier for this GeneratedCode.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Set the list of paths to mark generated in version control.
    pub fn with_vcs_generated_paths(&self, paths: Vec<impl Into<String>>) -> GeneratedCode {
        let mut query = self.selection.select("withVcsGeneratedPaths");
        query = query.arg(
            "paths",
            paths.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        GeneratedCode {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Set the list of paths to ignore in version control.
    pub fn with_vcs_ignored_paths(&self, paths: Vec<impl Into<String>>) -> GeneratedCode {
        let mut query = self.selection.select("withVcsIgnoredPaths");
        query = query.arg(
            "paths",
            paths.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        GeneratedCode {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The directory containing the generated code.
    pub fn code(&self) -> Directory {
        let query = self.selection.select("code");
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// List of paths to mark generated in version control (i.e. .gitattributes).
    pub async fn vcs_generated_paths(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("vcsGeneratedPaths");
        query.execute(self.graphql_client.clone()).await
    }
    /// List of paths to ignore in version control (i.e. .gitignore).
    pub async fn vcs_ignored_paths(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("vcsIgnoredPaths");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for GeneratedCode {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Generator {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for Generator {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Generator {
    fn graphql_type() -> &'static str {
        "Generator"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Generator {
    /// A unique identifier for this Generator.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Run the generator and return its changes.
    pub fn changeset(&self) -> Changeset {
        let query = self.selection.select("changeset");
        Changeset {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Run the generator and retain its result.
    pub fn sync(&self) -> Generator {
        let query = self.selection.select("sync");
        Generator {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// A check that passes when this generator would produce no changes.
    pub fn stale(&self) -> Check {
        let query = self.selection.select("stale");
        Check {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for Generator {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct GitBundle {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for GitBundle {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for GitBundle {
    fn graphql_type() -> &'static str {
        "GitBundle"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl GitBundle {
    /// A unique identifier for this GitBundle.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Perform full structural verification of the bundle and error if it is malformed.
    pub fn validate(&self) -> GitBundle {
        let query = self.selection.select("validate");
        GitBundle {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return the bundle bytes as a File.
    pub fn as_file(&self) -> File {
        let query = self.selection.select("asFile");
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Commits that must already exist wherever this bundle is applied.
    pub async fn prerequisite_shas(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("prerequisiteShas");
        query.execute(self.graphql_client.clone()).await
    }
    /// Bundle format version (2 or 3).
    pub async fn version(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("version");
        query.execute(self.graphql_client.clone()).await
    }
    /// Object format capability: sha1 or sha256.
    pub async fn object_format(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("objectFormat");
        query.execute(self.graphql_client.clone()).await
    }
    /// Refs advertised by the bundle and the object IDs they resolve to.
    pub async fn refs(&self) -> Result<Vec<GitBundleRef>, DaggerError> {
        let query = self.selection.select("refs");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| GitBundleRef {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("GitBundleRef"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
}
impl Node for GitBundle {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct GitBundleRef {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for GitBundleRef {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for GitBundleRef {
    fn graphql_type() -> &'static str {
        "GitBundleRef"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl GitBundleRef {
    /// A unique identifier for this GitBundleRef.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The advertised ref name.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// The object ID the advertised ref resolves to.
    pub async fn sha(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("sha");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for GitBundleRef {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct GitCommit {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct GitCommitReleaseTagOpts {
    /// Include pre-release tags when choosing the latest tag.
    #[builder(setter(into, strip_option), default)]
    pub include_pre_release: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct GitCommitAncestorReleaseTagOpts {
    /// Include pre-release tags when choosing the latest tag.
    #[builder(setter(into, strip_option), default)]
    pub include_pre_release: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct GitCommitTreeOpts {
    /// The depth of the tree to fetch.
    #[builder(setter(into, strip_option), default)]
    pub depth: Option<isize>,
    /// Set to true to discard .git directory.
    #[builder(setter(into, strip_option), default)]
    pub discard_git_dir: Option<bool>,
    /// Set to true to populate tag refs in the local checkout .git.
    #[builder(setter(into, strip_option), default)]
    pub include_tags: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct GitCommitChangesOpts {
    /// Use this commit as the comparison base instead of the first parent. The comparison commit may belong to an unrelated history or repository.
    #[builder(setter(into, strip_option), default)]
    pub against: Option<Id>,
}
impl IntoID<Id> for GitCommit {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for GitCommit {
    fn graphql_type() -> &'static str {
        "GitCommit"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl GitCommit {
    /// A unique identifier for this GitCommit.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The latest semver release tag that points directly at this commit.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn release_tag(&self) -> Result<Option<GitRef>, DaggerError> {
        let query = self.selection.select("releaseTag");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| GitRef {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("GitRef"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// The latest semver release tag that points directly at this commit.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn release_tag_opts(
        &self,
        opts: GitCommitReleaseTagOpts,
    ) -> Result<Option<GitRef>, DaggerError> {
        let mut query = self.selection.select("releaseTag");
        if let Some(include_pre_release) = opts.include_pre_release {
            query = query.arg("includePreRelease", include_pre_release);
        }
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| GitRef {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("GitRef"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// The latest semver release tag reachable from this commit.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn ancestor_release_tag(&self) -> Result<Option<GitRef>, DaggerError> {
        let query = self.selection.select("ancestorReleaseTag");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| GitRef {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("GitRef"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// The latest semver release tag reachable from this commit.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn ancestor_release_tag_opts(
        &self,
        opts: GitCommitAncestorReleaseTagOpts,
    ) -> Result<Option<GitRef>, DaggerError> {
        let mut query = self.selection.select("ancestorReleaseTag");
        if let Some(include_pre_release) = opts.include_pre_release {
            query = query.arg("includePreRelease", include_pre_release);
        }
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| GitRef {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("GitRef"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// The filesystem tree at this commit.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn tree(&self) -> Directory {
        let query = self.selection.select("tree");
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The filesystem tree at this commit.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn tree_opts(&self, opts: GitCommitTreeOpts) -> Directory {
        let mut query = self.selection.select("tree");
        if let Some(discard_git_dir) = opts.discard_git_dir {
            query = query.arg("discardGitDir", discard_git_dir);
        }
        if let Some(depth) = opts.depth {
            query = query.arg("depth", depth);
        }
        if let Some(include_tags) = opts.include_tags {
            query = query.arg("includeTags", include_tags);
        }
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns the changes from the first parent to this commit, excluding Git metadata.
    /// Root commits are compared with an empty tree. Merge commits are compared with their first parent, not a merge base.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn changes(&self) -> Changeset {
        let query = self.selection.select("changes");
        Changeset {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns the changes from the first parent to this commit, excluding Git metadata.
    /// Root commits are compared with an empty tree. Merge commits are compared with their first parent, not a merge base.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn changes_opts(&self, opts: GitCommitChangesOpts) -> Changeset {
        let mut query = self.selection.select("changes");
        if let Some(against) = opts.against {
            query = query.arg("against", against);
        }
        Changeset {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The full commit SHA.
    pub async fn sha(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("sha");
        query.execute(self.graphql_client.clone()).await
    }
    /// The abbreviated commit SHA.
    pub async fn short_sha(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("shortSha");
        query.execute(self.graphql_client.clone()).await
    }
    /// The ID of the commit's Git tree object.
    /// Commits with identical trees have identical contents and file modes.
    pub async fn tree_sha(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("treeSha");
        query.execute(self.graphql_client.clone()).await
    }
    /// Git author date, in RFC3339 format.
    pub async fn authored_date(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("authoredDate");
        query.execute(self.graphql_client.clone()).await
    }
    /// Git committer date, in RFC3339 format.
    pub async fn committed_date(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("committedDate");
        query.execute(self.graphql_client.clone()).await
    }
    /// Git author name.
    pub async fn author_name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("authorName");
        query.execute(self.graphql_client.clone()).await
    }
    /// Git author email.
    pub async fn author_email(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("authorEmail");
        query.execute(self.graphql_client.clone()).await
    }
    /// Git committer name.
    pub async fn committer_name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("committerName");
        query.execute(self.graphql_client.clone()).await
    }
    /// Git committer email.
    pub async fn committer_email(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("committerEmail");
        query.execute(self.graphql_client.clone()).await
    }
    /// Full commit message.
    pub async fn message(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("message");
        query.execute(self.graphql_client.clone()).await
    }
    /// First line of the commit message.
    pub async fn message_headline(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("messageHeadline");
        query.execute(self.graphql_client.clone()).await
    }
    /// Commit message body, excluding the headline.
    pub async fn message_body(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("messageBody");
        query.execute(self.graphql_client.clone()).await
    }
    /// Parent commit SHAs.
    pub async fn parent_shas(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("parentShas");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for GitCommit {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct GitHttpAuthProvider {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for GitHttpAuthProvider {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for GitHttpAuthProvider {
    fn graphql_type() -> &'static str {
        "GitHTTPAuthProvider"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl GitHttpAuthProvider {
    /// A unique identifier for this GitHTTPAuthProvider.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The dedicated socket of this host provider. Custom providers cannot expose their underlying socket.
    pub fn socket(&self) -> Socket {
        let query = self.selection.select("socket");
        Socket {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for GitHttpAuthProvider {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct GitPushResult {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for GitPushResult {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for GitPushResult {
    fn graphql_type() -> &'static str {
        "GitPushResult"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl GitPushResult {
    /// A unique identifier for this GitPushResult.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The previous remote object ID; empty when the ref was created.
    pub async fn previous_sha(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("previousSha");
        query.execute(self.graphql_client.clone()).await
    }
    /// The fully qualified remote ref.
    pub async fn r#ref(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("ref");
        query.execute(self.graphql_client.clone()).await
    }
    /// The object ID pushed to the remote.
    pub async fn sha(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("sha");
        query.execute(self.graphql_client.clone()).await
    }
    /// How the remote ref was updated.
    pub async fn disposition(&self) -> Result<GitPushDisposition, DaggerError> {
        let query = self.selection.select("disposition");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for GitPushResult {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct GitRef {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct GitRefPushOpts<'a> {
    /// Destination branch; a refs/ prefix is used verbatim. Defaults to this ref's branch name. Required for detached and non-branch refs.
    #[builder(setter(into, strip_option), default)]
    pub branch: Option<&'a str>,
    /// Optional lease: a full lowercase object ID allows replacement only if the remote ref still has that value. Checked even for up-to-date pushes. Empty or omitted uses normal non-force rules, creating the ref if it does not exist.
    #[builder(setter(into, strip_option), default)]
    pub expected_remote_sha: Option<&'a str>,
    /// Name of a registered remote to push to (see GitRepository.withRemote). Defaults to origin. The remote's push URLs, or its URL, become the destination; more than one push URL requires an explicit to instead.
    #[builder(setter(into, strip_option), default)]
    pub remote: Option<&'a str>,
    /// Destination remote repository. Defaults to the origin remote's push routing, or the source's repository URL when none is registered. Required when the source has no remote URL.
    #[builder(setter(into, strip_option), default)]
    pub to: Option<Id>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct GitRefTreeOpts {
    /// The depth of the tree to fetch.
    #[builder(setter(into, strip_option), default)]
    pub depth: Option<isize>,
    /// Set to true to discard .git directory.
    #[builder(setter(into, strip_option), default)]
    pub discard_git_dir: Option<bool>,
    /// Set to true to populate tag refs in the local checkout .git.
    #[builder(setter(into, strip_option), default)]
    pub include_tags: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct GitRefLogOpts<'a> {
    /// Exclude commits reachable from this ref, i.e. only list commits added on top of it.
    #[builder(setter(into, strip_option), default)]
    pub base: Option<Id>,
    /// Maximum number of commits to return.
    #[builder(setter(into, strip_option), default)]
    pub limit: Option<isize>,
    /// Only include commits touching these paths, relative to the root of the repository.
    #[builder(setter(into, strip_option), default)]
    pub paths: Option<Vec<&'a str>>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct GitRefWithCommitOpts<'a> {
    /// Allow a commit whose tree matches its parent, including when the supplied edits are already present. Defaults to false.
    #[builder(setter(into, strip_option), default)]
    pub allow_empty: Option<bool>,
    /// RFC3339 committer date. Defaults to date.
    #[builder(setter(into, strip_option), default)]
    pub committer_date: Option<&'a str>,
    /// Committer email. Defaults to authorEmail.
    #[builder(setter(into, strip_option), default)]
    pub committer_email: Option<&'a str>,
    /// Committer name. Defaults to authorName.
    #[builder(setter(into, strip_option), default)]
    pub committer_name: Option<&'a str>,
    /// Add a Signed-off-by trailer using the commit author's name and email.
    #[builder(setter(into, strip_option), default)]
    pub signoff: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct GitRefAsWorkspaceOpts<'a> {
    /// Current working directory inside the workspace root. Defaults to the workspace root.
    #[builder(setter(into, strip_option), default)]
    pub cwd: Option<&'a str>,
}
impl IntoID<Id> for GitRef {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for GitRef {
    fn graphql_type() -> &'static str {
        "GitRef"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl GitRef {
    /// A unique identifier for this GitRef.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Push this ref's commit and history to a remote repository using the destination's credentials.
    /// The source can come from a remote repository or an engine-side Git repository. To publish a workspace's commits, use Workspace.git.head.push. Pushing does not modify the calling client's checkout, and checkout hooks do not run.
    /// A missing remote ref is created. Without a lease, Git's normal non-force rules apply. Each invocation performs a push; loading the returned receipt does not push again.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn push(&self) -> GitPushResult {
        let query = self.selection.select("push");
        GitPushResult {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Push this ref's commit and history to a remote repository using the destination's credentials.
    /// The source can come from a remote repository or an engine-side Git repository. To publish a workspace's commits, use Workspace.git.head.push. Pushing does not modify the calling client's checkout, and checkout hooks do not run.
    /// A missing remote ref is created. Without a lease, Git's normal non-force rules apply. Each invocation performs a push; loading the returned receipt does not push again.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn push_opts<'a>(&self, opts: GitRefPushOpts<'a>) -> GitPushResult {
        let mut query = self.selection.select("push");
        if let Some(to) = opts.to {
            query = query.arg("to", to);
        }
        if let Some(remote) = opts.remote {
            query = query.arg("remote", remote);
        }
        if let Some(branch) = opts.branch {
            query = query.arg("branch", branch);
        }
        if let Some(expected_remote_sha) = opts.expected_remote_sha {
            query = query.arg("expectedRemoteSha", expected_remote_sha);
        }
        GitPushResult {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The commit this ref resolves to.
    pub fn target_commit(&self) -> GitCommit {
        let query = self.selection.select("targetCommit");
        GitCommit {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The resolved commit SHA at this ref.
    pub async fn commit_sha(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("commitSha");
        query.execute(self.graphql_client.clone()).await
    }
    /// The filesystem tree at this ref.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn tree(&self) -> Directory {
        let query = self.selection.select("tree");
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The filesystem tree at this ref.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn tree_opts(&self, opts: GitRefTreeOpts) -> Directory {
        let mut query = self.selection.select("tree");
        if let Some(discard_git_dir) = opts.discard_git_dir {
            query = query.arg("discardGitDir", discard_git_dir);
        }
        if let Some(depth) = opts.depth {
            query = query.arg("depth", depth);
        }
        if let Some(include_tags) = opts.include_tags {
            query = query.arg("includeTags", include_tags);
        }
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The resolved commit id at this ref.
    pub async fn commit(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("commit");
        query.execute(self.graphql_client.clone()).await
    }
    /// The resolved name of this ref.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// The resolved ref name at this ref.
    pub async fn r#ref(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("ref");
        query.execute(self.graphql_client.clone()).await
    }
    /// Return true when the other ref's commit equals this commit or is an ancestor of it.
    /// Compares commit history across branches, tags and detached refs. Incomplete or unavailable history is an error.
    ///
    /// # Arguments
    ///
    /// * `other` - The ref whose commit to look for in this ref's history.
    pub async fn contains(&self, other: impl IntoID<Id>) -> Result<bool, DaggerError> {
        let mut query = self.selection.select("contains");
        query = query.arg_lazy(
            "other",
            Box::new(move || {
                let other = other.clone();
                Box::pin(async move { other.into_id().await.unwrap().quote() })
            }),
        );
        query.execute(self.graphql_client.clone()).await
    }
    /// Find the best common ancestor between this ref and another ref.
    ///
    /// # Arguments
    ///
    /// * `other` - The other ref to compare against.
    pub fn common_ancestor(&self, other: impl IntoID<Id>) -> GitRef {
        let mut query = self.selection.select("commonAncestor");
        query = query.arg_lazy(
            "other",
            Box::new(move || {
                let other = other.clone();
                Box::pin(async move { other.into_id().await.unwrap().quote() })
            }),
        );
        GitRef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Commits reachable from this ref, newest first, starting with the commit this ref resolves to.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn log(&self) -> Result<Vec<GitCommit>, DaggerError> {
        let query = self.selection.select("log");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| GitCommit {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("GitCommit"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Commits reachable from this ref, newest first, starting with the commit this ref resolves to.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn log_opts<'a>(
        &self,
        opts: GitRefLogOpts<'a>,
    ) -> Result<Vec<GitCommit>, DaggerError> {
        let mut query = self.selection.select("log");
        if let Some(limit) = opts.limit {
            query = query.arg("limit", limit);
        }
        if let Some(paths) = opts.paths {
            query = query.arg("paths", paths);
        }
        if let Some(base) = opts.base {
            query = query.arg("base", base);
        }
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| GitCommit {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("GitCommit"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Create a single-parent commit on this ref by applying a changeset's edits.
    /// Three-way merges the changeset against this ref's tree, using its before snapshot as the base. Preserves compatible parent edits and fails on conflicts. Does not modify the input repository or host checkout.
    /// Identity and dates are explicit; neither client Git configuration nor the current clock is consulted.
    ///
    /// # Arguments
    ///
    /// * `changes` - Changes to apply. Use Changeset.filter to select paths before committing.
    /// * `message` - Commit message.
    /// * `date` - RFC3339 author date; also the default committer date.
    /// * `author_name` - Author name.
    /// * `author_email` - Author email.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_commit(
        &self,
        changes: impl IntoID<Id>,
        message: impl Into<String>,
        date: impl Into<String>,
        author_name: impl Into<String>,
        author_email: impl Into<String>,
    ) -> GitRef {
        let mut query = self.selection.select("withCommit");
        query = query.arg_lazy(
            "changes",
            Box::new(move || {
                let changes = changes.clone();
                Box::pin(async move { changes.into_id().await.unwrap().quote() })
            }),
        );
        query = query.arg("message", message.into());
        query = query.arg("date", date.into());
        query = query.arg("authorName", author_name.into());
        query = query.arg("authorEmail", author_email.into());
        GitRef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Create a single-parent commit on this ref by applying a changeset's edits.
    /// Three-way merges the changeset against this ref's tree, using its before snapshot as the base. Preserves compatible parent edits and fails on conflicts. Does not modify the input repository or host checkout.
    /// Identity and dates are explicit; neither client Git configuration nor the current clock is consulted.
    ///
    /// # Arguments
    ///
    /// * `changes` - Changes to apply. Use Changeset.filter to select paths before committing.
    /// * `message` - Commit message.
    /// * `date` - RFC3339 author date; also the default committer date.
    /// * `author_name` - Author name.
    /// * `author_email` - Author email.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_commit_opts<'a>(
        &self,
        changes: impl IntoID<Id>,
        message: impl Into<String>,
        date: impl Into<String>,
        author_name: impl Into<String>,
        author_email: impl Into<String>,
        opts: GitRefWithCommitOpts<'a>,
    ) -> GitRef {
        let mut query = self.selection.select("withCommit");
        query = query.arg_lazy(
            "changes",
            Box::new(move || {
                let changes = changes.clone();
                Box::pin(async move { changes.into_id().await.unwrap().quote() })
            }),
        );
        query = query.arg("message", message.into());
        query = query.arg("date", date.into());
        query = query.arg("authorName", author_name.into());
        query = query.arg("authorEmail", author_email.into());
        if let Some(committer_name) = opts.committer_name {
            query = query.arg("committerName", committer_name);
        }
        if let Some(committer_email) = opts.committer_email {
            query = query.arg("committerEmail", committer_email);
        }
        if let Some(committer_date) = opts.committer_date {
            query = query.arg("committerDate", committer_date);
        }
        if let Some(allow_empty) = opts.allow_empty {
            query = query.arg("allowEmpty", allow_empty);
        }
        if let Some(signoff) = opts.signoff {
            query = query.arg("signoff", signoff);
        }
        GitRef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this ref's repository with HEAD pinned to the selected commit.
    /// Preserves the original repository backend, connection information, and other refs. Does not modify a branch or checkout, or prune history.
    pub fn as_repository(&self) -> GitRepository {
        let query = self.selection.select("asRepository");
        GitRepository {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Creates a synthetic workspace from this git ref.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn as_workspace(&self) -> Workspace {
        let query = self.selection.select("asWorkspace");
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Creates a synthetic workspace from this git ref.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn as_workspace_opts<'a>(&self, opts: GitRefAsWorkspaceOpts<'a>) -> Workspace {
        let mut query = self.selection.select("asWorkspace");
        if let Some(cwd) = opts.cwd {
            query = query.arg("cwd", cwd);
        }
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for GitRef {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct GitRemote {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for GitRemote {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for GitRemote {
    fn graphql_type() -> &'static str {
        "GitRemote"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl GitRemote {
    /// A unique identifier for this GitRemote.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Access this remote's repository using its fetch URL and the caller's credentials, or the source's existing capability for this exact destination.
    /// HEAD is the remote's HEAD, independent of the workspace's selected commit. Remote registration alone does not grant credentials.
    pub fn repository(&self) -> GitRepository {
        let query = self.selection.select("repository");
        GitRepository {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The remote's name.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for GitRemote {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct GitRepository {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct GitRepositoryHeadOpts {
    /// Ignore the workspace lockfile for this lookup.
    #[builder(setter(into, strip_option), default)]
    pub no_lock: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct GitRepositoryRefOpts {
    /// Ignore the workspace lockfile for this lookup.
    #[builder(setter(into, strip_option), default)]
    pub no_lock: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct GitRepositoryBranchOpts {
    /// Ignore the workspace lockfile for this lookup.
    #[builder(setter(into, strip_option), default)]
    pub no_lock: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct GitRepositoryTagOpts {
    /// Ignore the workspace lockfile for this lookup.
    #[builder(setter(into, strip_option), default)]
    pub no_lock: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct GitRepositoryLatestOpts<'a> {
    /// Ignore the workspace lockfile for this lookup.
    #[builder(setter(into, strip_option), default)]
    pub no_lock: Option<bool>,
    /// Version query used to select the greatest matching release ref.
    #[builder(setter(into, strip_option), default)]
    pub version: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct GitRepositoryTagsOpts<'a> {
    /// Glob patterns (e.g., "refs/tags/v*").
    #[builder(setter(into, strip_option), default)]
    pub patterns: Option<Vec<&'a str>>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct GitRepositoryBranchesOpts<'a> {
    /// Glob patterns (e.g., "refs/tags/v*").
    #[builder(setter(into, strip_option), default)]
    pub patterns: Option<Vec<&'a str>>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct GitRepositoryBundleOpts {
    /// A Git ref whose reachable objects are omitted and recorded as a prerequisite.
    #[builder(setter(into, strip_option), default)]
    pub base: Option<Id>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct GitRepositoryWithBundleOpts<'a> {
    /// An optional remote ref hint for fetching a prerequisite when the remote does not allow fetches by object ID.
    #[builder(setter(into, strip_option), default)]
    pub prerequisite_ref: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct GitRepositoryWithRemoteOpts<'a> {
    /// Push destination, when pushes go somewhere other than url. Empty uses url.
    #[builder(setter(into, strip_option), default)]
    pub push_url: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct GitRepositoryAsWorkspaceOpts<'a> {
    /// Current working directory inside the workspace root. Defaults to the workspace root.
    #[builder(setter(into, strip_option), default)]
    pub cwd: Option<&'a str>,
}
impl IntoID<Id> for GitRepository {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for GitRepository {
    fn graphql_type() -> &'static str {
        "GitRepository"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl GitRepository {
    /// A unique identifier for this GitRepository.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Returns details for HEAD.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn head(&self) -> GitRef {
        let query = self.selection.select("head");
        GitRef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns details for HEAD.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn head_opts(&self, opts: GitRepositoryHeadOpts) -> GitRef {
        let mut query = self.selection.select("head");
        if let Some(no_lock) = opts.no_lock {
            query = query.arg("noLock", no_lock);
        }
        GitRef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns details of a ref.
    ///
    /// # Arguments
    ///
    /// * `name` - Ref's name (can be a commit identifier, a tag name, a branch name, or a fully-qualified ref).
    ///
    /// Commit identifiers may be abbreviated: an unambiguous hex prefix (4-40 characters) of a commit SHA resolves like git rev-parse, with named refs taking precedence, to the full SHA. A remote repository that has not fetched the commit yet fetches the history of the refs it advertises to find it, so only commits reachable from those refs can be abbreviated.
    ///
    /// The name may be followed by git revision suffixes, applied left to right: `~N` follows first parents N times and `^N` selects the Nth parent (`~` and `^` mean 1, `^0` is the commit itself), e.g. `HEAD~3`, `main^2` or `abc1234~2`. The result is a detached ref of the resulting commit; remote repositories fetch the history the walk needs. Other git revision syntax (`^{...}`, `@{...}`, `:path`, ranges) is not supported.
    ///
    /// A repository derived from a remote one (e.g. a workspace's history after a snapshot or commit) resolves names and commits it does not contain itself through that remote, with its authentication. Its branches and tags listings include the remote's.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn r#ref(&self, name: impl Into<String>) -> GitRef {
        let mut query = self.selection.select("ref");
        query = query.arg("name", name.into());
        GitRef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns details of a ref.
    ///
    /// # Arguments
    ///
    /// * `name` - Ref's name (can be a commit identifier, a tag name, a branch name, or a fully-qualified ref).
    ///
    /// Commit identifiers may be abbreviated: an unambiguous hex prefix (4-40 characters) of a commit SHA resolves like git rev-parse, with named refs taking precedence, to the full SHA. A remote repository that has not fetched the commit yet fetches the history of the refs it advertises to find it, so only commits reachable from those refs can be abbreviated.
    ///
    /// The name may be followed by git revision suffixes, applied left to right: `~N` follows first parents N times and `^N` selects the Nth parent (`~` and `^` mean 1, `^0` is the commit itself), e.g. `HEAD~3`, `main^2` or `abc1234~2`. The result is a detached ref of the resulting commit; remote repositories fetch the history the walk needs. Other git revision syntax (`^{...}`, `@{...}`, `:path`, ranges) is not supported.
    ///
    /// A repository derived from a remote one (e.g. a workspace's history after a snapshot or commit) resolves names and commits it does not contain itself through that remote, with its authentication. Its branches and tags listings include the remote's.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn r#ref_opts(&self, name: impl Into<String>, opts: GitRepositoryRefOpts) -> GitRef {
        let mut query = self.selection.select("ref");
        query = query.arg("name", name.into());
        if let Some(no_lock) = opts.no_lock {
            query = query.arg("noLock", no_lock);
        }
        GitRef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns details of a branch.
    ///
    /// # Arguments
    ///
    /// * `name` - Branch's name (e.g., "main").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn branch(&self, name: impl Into<String>) -> GitRef {
        let mut query = self.selection.select("branch");
        query = query.arg("name", name.into());
        GitRef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns details of a branch.
    ///
    /// # Arguments
    ///
    /// * `name` - Branch's name (e.g., "main").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn branch_opts(&self, name: impl Into<String>, opts: GitRepositoryBranchOpts) -> GitRef {
        let mut query = self.selection.select("branch");
        query = query.arg("name", name.into());
        if let Some(no_lock) = opts.no_lock {
            query = query.arg("noLock", no_lock);
        }
        GitRef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns details of a tag.
    ///
    /// # Arguments
    ///
    /// * `name` - Tag's name (e.g., "v0.3.9").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn tag(&self, name: impl Into<String>) -> GitRef {
        let mut query = self.selection.select("tag");
        query = query.arg("name", name.into());
        GitRef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns details of a tag.
    ///
    /// # Arguments
    ///
    /// * `name` - Tag's name (e.g., "v0.3.9").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn tag_opts(&self, name: impl Into<String>, opts: GitRepositoryTagOpts) -> GitRef {
        let mut query = self.selection.select("tag");
        query = query.arg("name", name.into());
        if let Some(no_lock) = opts.no_lock {
            query = query.arg("noLock", no_lock);
        }
        GitRef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns details of a commit.
    ///
    /// # Arguments
    ///
    /// * `id` - Identifier of the commit (e.g., "b6315d8f2810962c601af73f86831f6866ea798b").
    ///
    /// May be abbreviated to an unambiguous hex prefix (4-40 characters), which is expanded to the full SHA. A remote repository that has not fetched the commit yet fetches the history of the refs it advertises to find it.
    pub fn commit(&self, id: impl Into<String>) -> GitCommit {
        let mut query = self.selection.select("commit");
        query = query.arg("id", id.into());
        GitCommit {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return the latest stable release tag, falling back to HEAD when no release exists.
    /// Release selection accepts an optional "v" prefix, incomplete versions, and zero-padded numeric components. This operation is pinned unless noLock is enabled.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn latest(&self) -> GitRef {
        let query = self.selection.select("latest");
        GitRef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return the latest stable release tag, falling back to HEAD when no release exists.
    /// Release selection accepts an optional "v" prefix, incomplete versions, and zero-padded numeric components. This operation is pinned unless noLock is enabled.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn latest_opts<'a>(&self, opts: GitRepositoryLatestOpts<'a>) -> GitRef {
        let mut query = self.selection.select("latest");
        if let Some(version) = opts.version {
            query = query.arg("version", version);
        }
        if let Some(no_lock) = opts.no_lock {
            query = query.arg("noLock", no_lock);
        }
        GitRef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// tags that match any of the given glob patterns.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn tags(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("tags");
        query.execute(self.graphql_client.clone()).await
    }
    /// tags that match any of the given glob patterns.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn tags_opts<'a>(
        &self,
        opts: GitRepositoryTagsOpts<'a>,
    ) -> Result<Vec<String>, DaggerError> {
        let mut query = self.selection.select("tags");
        if let Some(patterns) = opts.patterns {
            query = query.arg("patterns", patterns);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// branches that match any of the given glob patterns.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn branches(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("branches");
        query.execute(self.graphql_client.clone()).await
    }
    /// branches that match any of the given glob patterns.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn branches_opts<'a>(
        &self,
        opts: GitRepositoryBranchesOpts<'a>,
    ) -> Result<Vec<String>, DaggerError> {
        let mut query = self.selection.select("branches");
        if let Some(patterns) = opts.patterns {
            query = query.arg("patterns", patterns);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// Pack the given refs and the objects needed to reconstruct them into a Git bundle.
    ///
    /// # Arguments
    ///
    /// * `refs` - Refs to advertise in the bundle. At least one named ref is required.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn bundle(&self, refs: Vec<impl Into<String>>) -> GitBundle {
        let mut query = self.selection.select("bundle");
        query = query.arg(
            "refs",
            refs.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        GitBundle {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Pack the given refs and the objects needed to reconstruct them into a Git bundle.
    ///
    /// # Arguments
    ///
    /// * `refs` - Refs to advertise in the bundle. At least one named ref is required.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn bundle_opts(
        &self,
        refs: Vec<impl Into<String>>,
        opts: GitRepositoryBundleOpts,
    ) -> GitBundle {
        let mut query = self.selection.select("bundle");
        query = query.arg(
            "refs",
            refs.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        if let Some(base) = opts.base {
            query = query.arg("base", base);
        }
        GitBundle {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Import a Git bundle after fetching and verifying all of its prerequisites.
    ///
    /// # Arguments
    ///
    /// * `bundle` - The Git bundle to import.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_bundle(&self, bundle: impl IntoID<Id>) -> GitRepository {
        let mut query = self.selection.select("withBundle");
        query = query.arg_lazy(
            "bundle",
            Box::new(move || {
                let bundle = bundle.clone();
                Box::pin(async move { bundle.into_id().await.unwrap().quote() })
            }),
        );
        GitRepository {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Import a Git bundle after fetching and verifying all of its prerequisites.
    ///
    /// # Arguments
    ///
    /// * `bundle` - The Git bundle to import.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_bundle_opts<'a>(
        &self,
        bundle: impl IntoID<Id>,
        opts: GitRepositoryWithBundleOpts<'a>,
    ) -> GitRepository {
        let mut query = self.selection.select("withBundle");
        query = query.arg_lazy(
            "bundle",
            Box::new(move || {
                let bundle = bundle.clone();
                Box::pin(async move { bundle.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(prerequisite_ref) = opts.prerequisite_ref {
            query = query.arg("prerequisiteRef", prerequisite_ref);
        }
        GitRepository {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Register a named remote on this repository, replacing any registered remote of the same name.
    /// Registered remotes are recorded in checkouts materialized from this repository (GitRef.tree, Workspace.git.directory), so remote-aware tooling like gh can resolve and fetch from them. The origin remote also routes push when no explicit destination is passed: its push URL, or its URL, becomes the default destination.
    /// Routing metadata only, never a credential grant: pushes still authenticate with the caller's own credentials and require approval as usual.
    ///
    /// # Arguments
    ///
    /// * `name` - The remote's name, e.g. "origin" or "upstream".
    /// * `url` - The remote's fetch URL.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_remote(&self, name: impl Into<String>, url: impl Into<String>) -> GitRepository {
        let mut query = self.selection.select("withRemote");
        query = query.arg("name", name.into());
        query = query.arg("url", url.into());
        GitRepository {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Register a named remote on this repository, replacing any registered remote of the same name.
    /// Registered remotes are recorded in checkouts materialized from this repository (GitRef.tree, Workspace.git.directory), so remote-aware tooling like gh can resolve and fetch from them. The origin remote also routes push when no explicit destination is passed: its push URL, or its URL, becomes the default destination.
    /// Routing metadata only, never a credential grant: pushes still authenticate with the caller's own credentials and require approval as usual.
    ///
    /// # Arguments
    ///
    /// * `name` - The remote's name, e.g. "origin" or "upstream".
    /// * `url` - The remote's fetch URL.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_remote_opts<'a>(
        &self,
        name: impl Into<String>,
        url: impl Into<String>,
        opts: GitRepositoryWithRemoteOpts<'a>,
    ) -> GitRepository {
        let mut query = self.selection.select("withRemote");
        query = query.arg("name", name.into());
        query = query.arg("url", url.into());
        if let Some(push_url) = opts.push_url {
            query = query.arg("pushUrl", push_url);
        }
        GitRepository {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// List this repository's named remotes, with registered remotes overriding configured ones. Does not contact remote servers.
    pub async fn remotes(&self) -> Result<Vec<GitRemote>, DaggerError> {
        let query = self.selection.select("remotes");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| GitRemote {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("GitRemote"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Look up a remote by name. Fails when the remote does not exist.
    ///
    /// # Arguments
    ///
    /// * `name` - The remote's name.
    pub fn remote(&self, name: impl Into<String>) -> GitRemote {
        let mut query = self.selection.select("remote");
        query = query.arg("name", name.into());
        GitRemote {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return the sole remote, otherwise origin, otherwise the selected branch's upstream remote, otherwise null.
    /// Frozen workspaces retain their captured upstream selection. Does not contact remote servers.
    pub async fn default_remote(&self) -> Result<Option<GitRemote>, DaggerError> {
        let query = self.selection.select("defaultRemote");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| GitRemote {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("GitRemote"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// Replace this repository's storage with the supplied self-contained Git repository, retaining its logical URL and push destinations.
    /// Accepts a whole checkout (including .git and pending file edits), .git contents, or a bare repository. Does not initialize a repository, merge histories, or modify either input.
    /// The receiver's logical routing wins over the supplied Git configuration; that configuration is not rewritten. Use Directory.asGit to open the supplied repository without retaining the receiver's routing.
    /// When the receiver is a remote repository (or was derived from one), that remote is retained with its authentication: refs the supplied storage does not contain resolve through it.
    ///
    /// # Arguments
    ///
    /// * `directory` - Existing Git storage to open. Git metadata and object dependencies must be contained in this directory.
    pub fn with_contents(&self, directory: impl IntoID<Id>) -> GitRepository {
        let mut query = self.selection.select("withContents");
        query = query.arg_lazy(
            "directory",
            Box::new(move || {
                let directory = directory.clone();
                Box::pin(async move { directory.into_id().await.unwrap().quote() })
            }),
        );
        GitRepository {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns the changeset of uncommitted changes in the git repository.
    pub fn uncommitted(&self) -> Changeset {
        let query = self.selection.select("uncommitted");
        Changeset {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Creates a synthetic workspace from this repository's HEAD and uncommitted file changes.
    /// Pending changes are applied at the repository root. The staging split is not preserved. The source repository is not modified.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn as_workspace(&self) -> Workspace {
        let query = self.selection.select("asWorkspace");
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Creates a synthetic workspace from this repository's HEAD and uncommitted file changes.
    /// Pending changes are applied at the repository root. The staging split is not preserved. The source repository is not modified.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn as_workspace_opts<'a>(&self, opts: GitRepositoryAsWorkspaceOpts<'a>) -> Workspace {
        let mut query = self.selection.select("asWorkspace");
        if let Some(cwd) = opts.cwd {
            query = query.arg("cwd", cwd);
        }
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The URL of the git repository.
    pub async fn url(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("url");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for GitRepository {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct HttpState {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for HttpState {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for HttpState {
    fn graphql_type() -> &'static str {
        "HTTPState"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl HttpState {
    /// A unique identifier for this HTTPState.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for HttpState {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct HealthcheckConfig {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for HealthcheckConfig {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for HealthcheckConfig {
    fn graphql_type() -> &'static str {
        "HealthcheckConfig"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl HealthcheckConfig {
    /// A unique identifier for this HealthcheckConfig.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Healthcheck command arguments.
    pub async fn args(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("args");
        query.execute(self.graphql_client.clone()).await
    }
    /// Healthcheck command is a shell command.
    pub async fn shell(&self) -> Result<bool, DaggerError> {
        let query = self.selection.select("shell");
        query.execute(self.graphql_client.clone()).await
    }
    /// Healthcheck timeout. Example:3s
    pub async fn timeout(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("timeout");
        query.execute(self.graphql_client.clone()).await
    }
    /// Interval between running healthcheck. Example:30s
    pub async fn interval(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("interval");
        query.execute(self.graphql_client.clone()).await
    }
    /// StartPeriod allows for failures during this initial startup period which do not count towards maximum number of retries. Example:0s
    pub async fn start_period(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("startPeriod");
        query.execute(self.graphql_client.clone()).await
    }
    /// StartInterval configures the duration between checks during the startup phase. Example:5s
    pub async fn start_interval(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("startInterval");
        query.execute(self.graphql_client.clone()).await
    }
    /// The maximum number of consecutive failures before the container is marked as unhealthy. Example:3
    pub async fn retries(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("retries");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for HealthcheckConfig {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Host {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct HostDirectoryOpts<'a> {
    /// Exclude artifacts that match the given pattern (e.g., ["node_modules/", ".git*"]).
    #[builder(setter(into, strip_option), default)]
    pub exclude: Option<Vec<&'a str>>,
    /// Apply .gitignore filter rules inside the directory
    #[builder(setter(into, strip_option), default)]
    pub gitignore: Option<bool>,
    /// Include only artifacts that match the given pattern (e.g., ["app/", "package.*"]).
    #[builder(setter(into, strip_option), default)]
    pub include: Option<Vec<&'a str>>,
    /// If true, the directory will always be reloaded from the host.
    #[builder(setter(into, strip_option), default)]
    pub no_cache: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct HostFileOpts {
    /// If true, the file will always be reloaded from the host.
    #[builder(setter(into, strip_option), default)]
    pub no_cache: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct HostFindUpOpts {
    #[builder(setter(into, strip_option), default)]
    pub no_cache: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct HostTunnelOpts {
    /// Listen on all host interfaces (0.0.0.0). Other machines can then connect to the TCP endpoints.
    #[builder(setter(into, strip_option), default)]
    pub all_interfaces: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct HostServiceOpts<'a> {
    /// Upstream host to forward traffic to.
    #[builder(setter(into, strip_option), default)]
    pub host: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct HostStopMachineOpts {
    /// Permit stopping a VM with active operations.
    #[builder(setter(into, strip_option), default)]
    pub force: Option<bool>,
}
impl IntoID<Id> for Host {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Host {
    fn graphql_type() -> &'static str {
        "Host"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Host {
    /// A unique identifier for this Host.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The current client's git-auth, mac, registry-auth and secrets sockets. The secrets endpoint denies all requests unless the owner grants specific references. Only give these endpoints to trusted code. The auth endpoints can read credentials. The mac endpoint grants VM execution and terminal access.
    pub fn providers(&self) -> Service {
        let query = self.selection.select("providers");
        Service {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Accesses a directory on the host.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the directory to access (e.g., ".").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn directory(&self, path: impl Into<String>) -> Directory {
        let mut query = self.selection.select("directory");
        query = query.arg("path", path.into());
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Accesses a directory on the host.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the directory to access (e.g., ".").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn directory_opts<'a>(
        &self,
        path: impl Into<String>,
        opts: HostDirectoryOpts<'a>,
    ) -> Directory {
        let mut query = self.selection.select("directory");
        query = query.arg("path", path.into());
        if let Some(exclude) = opts.exclude {
            query = query.arg("exclude", exclude);
        }
        if let Some(include) = opts.include {
            query = query.arg("include", include);
        }
        if let Some(no_cache) = opts.no_cache {
            query = query.arg("noCache", no_cache);
        }
        if let Some(gitignore) = opts.gitignore {
            query = query.arg("gitignore", gitignore);
        }
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Accesses a file on the host.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the file to retrieve (e.g., "README.md").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn file(&self, path: impl Into<String>) -> File {
        let mut query = self.selection.select("file");
        query = query.arg("path", path.into());
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Accesses a file on the host.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the file to retrieve (e.g., "README.md").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn file_opts(&self, path: impl Into<String>, opts: HostFileOpts) -> File {
        let mut query = self.selection.select("file");
        query = query.arg("path", path.into());
        if let Some(no_cache) = opts.no_cache {
            query = query.arg("noCache", no_cache);
        }
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Search for a file or directory by walking up the tree from system workdir. Return its relative path. If no match, return null
    ///
    /// # Arguments
    ///
    /// * `name` - name of the file or directory to search for
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn find_up(&self, name: impl Into<String>) -> Result<String, DaggerError> {
        let mut query = self.selection.select("findUp");
        query = query.arg("name", name.into());
        query.execute(self.graphql_client.clone()).await
    }
    /// Search for a file or directory by walking up the tree from system workdir. Return its relative path. If no match, return null
    ///
    /// # Arguments
    ///
    /// * `name` - name of the file or directory to search for
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn find_up_opts(
        &self,
        name: impl Into<String>,
        opts: HostFindUpOpts,
    ) -> Result<String, DaggerError> {
        let mut query = self.selection.select("findUp");
        query = query.arg("name", name.into());
        if let Some(no_cache) = opts.no_cache {
            query = query.arg("noCache", no_cache);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// Accesses a Unix socket on the host.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the Unix socket (e.g., "/var/run/docker.sock").
    pub fn unix_socket(&self, path: impl Into<String>) -> Socket {
        let mut query = self.selection.select("unixSocket");
        query = query.arg("path", path.into());
        Socket {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Make the TCP endpoints of a service available on the host, at their TCP ports.
    /// The tunnel listens on 127.0.0.1 by default. Port 0 selects a free host port.
    /// It fails for an endpoint at the forward level IP. It skips UDP endpoints.
    ///
    /// # Arguments
    ///
    /// * `service` - The service.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn tunnel(&self, service: impl IntoID<Id>) -> HostTunnel {
        let mut query = self.selection.select("tunnel");
        query = query.arg_lazy(
            "service",
            Box::new(move || {
                let service = service.clone();
                Box::pin(async move { service.into_id().await.unwrap().quote() })
            }),
        );
        HostTunnel {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Make the TCP endpoints of a service available on the host, at their TCP ports.
    /// The tunnel listens on 127.0.0.1 by default. Port 0 selects a free host port.
    /// It fails for an endpoint at the forward level IP. It skips UDP endpoints.
    ///
    /// # Arguments
    ///
    /// * `service` - The service.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn tunnel_opts(&self, service: impl IntoID<Id>, opts: HostTunnelOpts) -> HostTunnel {
        let mut query = self.selection.select("tunnel");
        query = query.arg_lazy(
            "service",
            Box::new(move || {
                let service = service.clone();
                Box::pin(async move { service.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(all_interfaces) = opts.all_interfaces {
            query = query.arg("allInterfaces", all_interfaces);
        }
        HostTunnel {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Creates a service that forwards traffic to a specified address via the host.
    ///
    /// # Arguments
    ///
    /// * `ports` - Ports to expose via the service, forwarding through the host network.
    ///
    /// If a port's frontend is unspecified or 0, it defaults to the same as the backend port.
    ///
    /// An empty set of ports is not valid; an error will be returned.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn service(&self, ports: Vec<PortForward>) -> Service {
        let mut query = self.selection.select("service");
        query = query.arg("ports", ports);
        Service {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Creates a service that forwards traffic to a specified address via the host.
    ///
    /// # Arguments
    ///
    /// * `ports` - Ports to expose via the service, forwarding through the host network.
    ///
    /// If a port's frontend is unspecified or 0, it defaults to the same as the backend port.
    ///
    /// An empty set of ports is not valid; an error will be returned.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn service_opts<'a>(&self, ports: Vec<PortForward>, opts: HostServiceOpts<'a>) -> Service {
        let mut query = self.selection.select("service");
        query = query.arg("ports", ports);
        if let Some(host) = opts.host {
            query = query.arg("host", host);
        }
        Service {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Accesses a container image on the host.
    ///
    /// # Arguments
    ///
    /// * `name` - Name of the image to access.
    pub fn container_image(&self, name: impl Into<String>) -> Container {
        let mut query = self.selection.select("containerImage");
        query = query.arg("name", name.into());
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// List VM reservations on the current client's host and report any inventory warnings.
    pub fn machine_inventory(&self) -> HostMachineInventory {
        let query = self.selection.select("machineInventory");
        HostMachineInventory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Inspect a VM reservation on the current client's host.
    ///
    /// # Arguments
    ///
    /// * `name` - Exact name as reported by the VM inventory.
    pub fn machine(&self, name: impl Into<String>) -> HostMachine {
        let mut query = self.selection.select("machine");
        query = query.arg("name", name.into());
        HostMachine {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Read VM capacity from the current client's host.
    pub fn machine_capacity(&self) -> HostMachineCapacity {
        let query = self.selection.select("machineCapacity");
        HostMachineCapacity {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Stop a VM reservation on the current client's host.
    ///
    /// # Arguments
    ///
    /// * `name` - Exact name as reported by the VM inventory.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn stop_machine(&self, name: impl Into<String>) -> Result<Void, DaggerError> {
        let mut query = self.selection.select("stopMachine");
        query = query.arg("name", name.into());
        query.execute(self.graphql_client.clone()).await
    }
    /// Stop a VM reservation on the current client's host.
    ///
    /// # Arguments
    ///
    /// * `name` - Exact name as reported by the VM inventory.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn stop_machine_opts(
        &self,
        name: impl Into<String>,
        opts: HostStopMachineOpts,
    ) -> Result<Void, DaggerError> {
        let mut query = self.selection.select("stopMachine");
        query = query.arg("name", name.into());
        if let Some(force) = opts.force {
            query = query.arg("force", force);
        }
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for Host {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct HostMachine {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for HostMachine {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for HostMachine {
    fn graphql_type() -> &'static str {
        "HostMachine"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl HostMachine {
    /// A unique identifier for this HostMachine.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Host that supplies this VM.
    pub async fn host(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("host");
        query.execute(self.graphql_client.clone()).await
    }
    /// VM provider.
    pub async fn provider(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("provider");
        query.execute(self.graphql_client.clone()).await
    }
    /// VM name on the provider.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// Reservation mode.
    pub async fn mode(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("mode");
        query.execute(self.graphql_client.clone()).await
    }
    /// State of the reservation record.
    pub async fn state(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("state");
        query.execute(self.graphql_client.clone()).await
    }
    /// Number of active operations, if known.
    pub async fn active_operations(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("activeOperations");
        query.execute(self.graphql_client.clone()).await
    }
    /// Idle grace deadline in RFC 3339 format, if known.
    pub async fn idle_until(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("idleUntil");
        query.execute(self.graphql_client.clone()).await
    }
    /// Trace IDs of the recorded operations.
    pub async fn trace_ids(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("traceIds");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for HostMachine {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct HostMachineCapacity {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for HostMachineCapacity {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for HostMachineCapacity {
    fn graphql_type() -> &'static str {
        "HostMachineCapacity"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl HostMachineCapacity {
    /// A unique identifier for this HostMachineCapacity.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Host that supplies these VMs.
    pub async fn host(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("host");
        query.execute(self.graphql_client.clone()).await
    }
    /// Configured limit on running VMs, if known.
    pub async fn limit(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("limit");
        query.execute(self.graphql_client.clone()).await
    }
    /// Observed number of running VMs, if known. More VMs can be running.
    pub async fn observed_running(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("observedRunning");
        query.execute(self.graphql_client.clone()).await
    }
    /// Number of requests waiting for capacity, if known.
    pub async fn waiting(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("waiting");
        query.execute(self.graphql_client.clone()).await
    }
    /// Problems that limited this snapshot.
    pub async fn warnings(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("warnings");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for HostMachineCapacity {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct HostMachineInventory {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for HostMachineInventory {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for HostMachineInventory {
    fn graphql_type() -> &'static str {
        "HostMachineInventory"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl HostMachineInventory {
    /// A unique identifier for this HostMachineInventory.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// VM reservations in this snapshot.
    pub async fn machines(&self) -> Result<Vec<HostMachine>, DaggerError> {
        let query = self.selection.select("machines");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| HostMachine {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("HostMachine"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Problems that limited this snapshot.
    pub async fn warnings(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("warnings");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for HostMachineInventory {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct HostTunnel {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for HostTunnel {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for HostTunnel {
    fn graphql_type() -> &'static str {
        "HostTunnel"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl HostTunnel {
    /// A unique identifier for this HostTunnel.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The local address of an endpoint, for example "127.0.0.1:54112", even when the tunnel listens on all interfaces. This starts the tunnel if needed.
    ///
    /// # Arguments
    ///
    /// * `endpoint` - The name of the endpoint.
    pub async fn address(&self, endpoint: impl Into<String>) -> Result<String, DaggerError> {
        let mut query = self.selection.select("address");
        query = query.arg("endpoint", endpoint.into());
        query.execute(self.graphql_client.clone()).await
    }
    /// Start the tunnel.
    pub async fn start(&self) -> Result<HostTunnel, DaggerError> {
        let query = self.selection.select("start");
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(HostTunnel {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("HostTunnel"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// Stop the tunnel.
    pub async fn stop(&self) -> Result<Void, DaggerError> {
        let query = self.selection.select("stop");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for HostTunnel {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Identifier {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct IdentifierFormatOpts {
    /// How to write acronyms and terms where a word starts with a capital.
    #[builder(setter(into, strip_option), default)]
    pub acronyms: Option<AcronymStyle>,
}
impl IntoID<Id> for Identifier {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Identifier {
    fn graphql_type() -> &'static str {
        "Identifier"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Identifier {
    /// A unique identifier for this Identifier.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Format the identifier in a casing.
    ///
    /// # Arguments
    ///
    /// * `casing` - The casing to format the identifier in.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn format(&self, casing: Casing) -> Result<String, DaggerError> {
        let mut query = self.selection.select("format");
        query = query.arg("casing", casing);
        query.execute(self.graphql_client.clone()).await
    }
    /// Format the identifier in a casing.
    ///
    /// # Arguments
    ///
    /// * `casing` - The casing to format the identifier in.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn format_opts(
        &self,
        casing: Casing,
        opts: IdentifierFormatOpts,
    ) -> Result<String, DaggerError> {
        let mut query = self.selection.select("format");
        query = query.arg("casing", casing);
        if let Some(acronyms) = opts.acronyms {
            query = query.arg("acronyms", acronyms);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// The name as given.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// The words that make up the name, in order.
    pub async fn words(&self) -> Result<Vec<IdentifierWord>, DaggerError> {
        let query = self.selection.select("words");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| IdentifierWord {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("IdentifierWord"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
}
impl Node for Identifier {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct IdentifierWord {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for IdentifierWord {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for IdentifierWord {
    fn graphql_type() -> &'static str {
        "IdentifierWord"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl IdentifierWord {
    /// A unique identifier for this IdentifierWord.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The dictionary entry this word matched, if any.
    pub async fn term(&self) -> Result<Option<NamingTerm>, DaggerError> {
        let query = self.selection.select("term");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| NamingTerm {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("NamingTerm"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// Standard spelling: "client" (WORD), "HTTP" (ACRONYM), "GitHub" (TERM).
    pub async fn text(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("text");
        query.execute(self.graphql_client.clone()).await
    }
    /// Trailing digits and/or a plural "s", in that order: SHA+"s", OAuth+"2", HTTP+"2s".
    pub async fn suffix(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("suffix");
        query.execute(self.graphql_client.clone()).await
    }
    /// The kind of word.
    pub async fn kind(&self) -> Result<IdentifierWordKind, DaggerError> {
        let query = self.selection.select("kind");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for IdentifierWord {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct InputTypeDef {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for InputTypeDef {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for InputTypeDef {
    fn graphql_type() -> &'static str {
        "InputTypeDef"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl InputTypeDef {
    /// A unique identifier for this InputTypeDef.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Static fields defined on this input object, if any.
    pub async fn fields(&self) -> Result<Vec<FieldTypeDef>, DaggerError> {
        let query = self.selection.select("fields");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| FieldTypeDef {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("FieldTypeDef"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// The name of the input object.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for InputTypeDef {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct InterfaceTypeDef {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for InterfaceTypeDef {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for InterfaceTypeDef {
    fn graphql_type() -> &'static str {
        "InterfaceTypeDef"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl InterfaceTypeDef {
    /// A unique identifier for this InterfaceTypeDef.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Functions defined on this interface, if any.
    pub async fn functions(&self) -> Result<Vec<Function>, DaggerError> {
        let query = self.selection.select("functions");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| Function {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("Function"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// The name of the interface.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// The doc string for the interface, if any.
    pub async fn description(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("description");
        query.execute(self.graphql_client.clone()).await
    }
    /// The location of this interface declaration.
    pub async fn source_map(&self) -> Result<Option<SourceMap>, DaggerError> {
        let query = self.selection.select("sourceMap");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| SourceMap {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("SourceMap"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// If this InterfaceTypeDef is associated with a Module, the name of the module. Unset otherwise.
    pub async fn source_module_name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("sourceModuleName");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for InterfaceTypeDef {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct JsonValue {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct JsonValueContentsOpts<'a> {
    /// Optional line prefix
    #[builder(setter(into, strip_option), default)]
    pub indent: Option<&'a str>,
    /// Pretty-print
    #[builder(setter(into, strip_option), default)]
    pub pretty: Option<bool>,
}
impl IntoID<Id> for JsonValue {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for JsonValue {
    fn graphql_type() -> &'static str {
        "JSONValue"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl JsonValue {
    /// A unique identifier for this JSONValue.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Return the value encoded as json
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn contents(&self) -> Result<Json, DaggerError> {
        let query = self.selection.select("contents");
        query.execute(self.graphql_client.clone()).await
    }
    /// Return the value encoded as json
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn contents_opts<'a>(
        &self,
        opts: JsonValueContentsOpts<'a>,
    ) -> Result<Json, DaggerError> {
        let mut query = self.selection.select("contents");
        if let Some(pretty) = opts.pretty {
            query = query.arg("pretty", pretty);
        }
        if let Some(indent) = opts.indent {
            query = query.arg("indent", indent);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// Return a new json value, decoded from the given content
    ///
    /// # Arguments
    ///
    /// * `contents` - New JSON-encoded contents
    pub fn with_contents(&self, contents: Json) -> JsonValue {
        let mut query = self.selection.select("withContents");
        query = query.arg("contents", contents);
        JsonValue {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Encode an integer to json
    ///
    /// # Arguments
    ///
    /// * `value` - New integer value
    pub fn new_integer(&self, value: isize) -> JsonValue {
        let mut query = self.selection.select("newInteger");
        query = query.arg("value", value);
        JsonValue {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Decode an integer from json
    pub async fn as_integer(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("asInteger");
        query.execute(self.graphql_client.clone()).await
    }
    /// Encode a string to json
    ///
    /// # Arguments
    ///
    /// * `value` - New string value
    pub fn new_string(&self, value: impl Into<String>) -> JsonValue {
        let mut query = self.selection.select("newString");
        query = query.arg("value", value.into());
        JsonValue {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Decode a string from json
    pub async fn as_string(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("asString");
        query.execute(self.graphql_client.clone()).await
    }
    /// Encode a boolean to json
    ///
    /// # Arguments
    ///
    /// * `value` - New boolean value
    pub fn new_boolean(&self, value: bool) -> JsonValue {
        let mut query = self.selection.select("newBoolean");
        query = query.arg("value", value);
        JsonValue {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Decode a boolean from json
    pub async fn as_boolean(&self) -> Result<bool, DaggerError> {
        let query = self.selection.select("asBoolean");
        query.execute(self.graphql_client.clone()).await
    }
    /// Decode an array from json
    pub async fn as_array(&self) -> Result<Vec<JsonValue>, DaggerError> {
        let query = self.selection.select("asArray");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| JsonValue {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("JSONValue"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// List fields of the encoded object
    pub async fn fields(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("fields");
        query.execute(self.graphql_client.clone()).await
    }
    /// Lookup the field at the given path, and return its value.
    ///
    /// # Arguments
    ///
    /// * `path` - Path of the field to lookup, encoded as an array of field names
    pub fn field(&self, path: Vec<impl Into<String>>) -> JsonValue {
        let mut query = self.selection.select("field");
        query = query.arg(
            "path",
            path.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        JsonValue {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Set a new field at the given path
    ///
    /// # Arguments
    ///
    /// * `path` - Path of the field to set, encoded as an array of field names
    /// * `value` - The new value of the field
    pub fn with_field(&self, path: Vec<impl Into<String>>, value: impl IntoID<Id>) -> JsonValue {
        let mut query = self.selection.select("withField");
        query = query.arg(
            "path",
            path.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        query = query.arg_lazy(
            "value",
            Box::new(move || {
                let value = value.clone();
                Box::pin(async move { value.into_id().await.unwrap().quote() })
            }),
        );
        JsonValue {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for JsonValue {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Llm {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct LlmArtifactsOpts<'a> {
    /// Include whole matrix addresses or path patterns, as with Workspace.artifacts.
    #[builder(setter(into, strip_option), default)]
    pub include: Option<Vec<&'a str>>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct LlmWithModelOpts<'a> {
    /// The provider serving the model, e.g. "openai". Overrides the provider otherwise inferred from the model name — useful when the name matches no known pattern (e.g. a fine-tune), or matches the wrong one.
    #[builder(setter(into, strip_option), default)]
    pub provider: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct LlmWithPromptOpts {
    /// The message's recorded provenance, when it arrived through an agent mailbox rather than from the user. Rendered to the model as an attribution header at request-build time.
    #[builder(setter(into, strip_option), default)]
    pub origin: Option<LlmMessageOriginInput>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct LlmWithContentOpts {
    /// The message's recorded provenance.
    #[builder(setter(into, strip_option), default)]
    pub origin: Option<LlmMessageOriginInput>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct LlmWithContentFileOpts<'a> {
    /// The media MIME type; inferred from the file's contents when omitted.
    #[builder(setter(into, strip_option), default)]
    pub mime_type: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct LlmWithResponseOpts {
    /// Cached input tokens read
    #[builder(setter(into, strip_option), default)]
    pub cached_token_reads: Option<isize>,
    /// Cached input tokens written
    #[builder(setter(into, strip_option), default)]
    pub cached_token_writes: Option<isize>,
    /// Uncached input tokens sent
    #[builder(setter(into, strip_option), default)]
    pub input_tokens: Option<isize>,
    /// Tokens received from the model, including text and tool calls
    #[builder(setter(into, strip_option), default)]
    pub output_tokens: Option<isize>,
    /// Total tokens consumed by this response
    #[builder(setter(into, strip_option), default)]
    pub total_tokens: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct LlmWithToolResultOpts {
    /// Ordered text and media returned by the tool
    #[builder(setter(into, strip_option), default)]
    pub blocks: Option<Vec<LlmContentBlockInput>>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct LlmWithToolsOpts<'a> {
    /// Method names to exclude from the toolset (e.g. constructors, entrypoints).
    #[builder(setter(into, strip_option), default)]
    pub except: Option<Vec<&'a str>>,
    /// Version of this binding's state contract. Recomposition preserves compatible state when the version is unchanged and resets to the newly bound object's defaults when it differs. Change this when the state layout changes incompatibly. Same-type tool returns retain the version. Module identity and ownership checks still apply.
    #[builder(setter(into, strip_option), default)]
    pub version: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct LlmLoopOpts {
    /// Cap the number of steps. The loop fails if the cap is reached before the model ends its turn.
    #[builder(setter(into, strip_option), default)]
    pub max_steps: Option<isize>,
    /// Cap the model's output tokens on each step. Defaults to the model's maximum.
    #[builder(setter(into, strip_option), default)]
    pub max_tokens: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct LlmStepOpts {
    /// Cap the model's output tokens for this step. Defaults to the model's maximum.
    #[builder(setter(into, strip_option), default)]
    pub max_tokens: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct LlmSpawnOpts<'a> {
    /// The loop error to create the agent with, for state FAILED. Refused with any other state.
    #[builder(setter(into, strip_option), default)]
    pub error: Option<&'a str>,
    /// Expertise to compose into the new agent's conversation. Agent arguments receive the new agent, which cannot be used until composition completes; if composition fails, the agent is left STOPPED.
    #[builder(setter(into, strip_option), default)]
    pub expertise: Option<Vec<Id>>,
    /// The runtime handle to restore the instance under, as published on its loop span as dagger.io/agent.id. Omit to mint a fresh instance.
    #[builder(setter(into, strip_option), default)]
    pub handle: Option<&'a str>,
    /// Display label for the agent — telemetry and error messages; carries no identity. Defaults to a short name derived from the conversation.
    #[builder(setter(into, strip_option), default)]
    pub name: Option<&'a str>,
    /// Recorded parent handle when restoring an agent. Lineage does not install a notification subscription. Requires a supplied handle. The parent must already be restored in this session and cannot be the agent itself or its descendant.
    #[builder(setter(into, strip_option), default)]
    pub parent_handle: Option<&'a str>,
    /// The lifecycle state to create the agent in, as facts on the entry: IDLE is ready to be prompted, PAUSED parks it, FAILED holds an error a resume retries past, STOPPED preserves a dormant snapshot that send or resume can relaunch.
    /// RUNNING and WAITING_INPUT are refused: they describe a loop, and a restored loop died with the session that published it — restore such an agent as IDLE, its interrupted turn's input still pending on the conversation.
    #[builder(setter(into, strip_option), default)]
    pub state: Option<AgentState>,
}
impl IntoID<Id> for Llm {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Llm {
    fn graphql_type() -> &'static str {
        "LLM"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Llm {
    /// A unique identifier for this LLM.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Expertise composed into this conversation, in order.
    pub async fn expertise(&self) -> Result<Vec<Expertise>, DaggerError> {
        let query = self.selection.select("expertise");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| Expertise {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("Expertise"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Run expertise on this conversation, passing it through each function in order, and record it in expertise.
    /// Composing an entry that is already recorded refreshes its module: the module's contributions are cleared, all of its recorded entries run again, and compatible tool state is kept. Other contributions are untouched.
    /// Agent arguments receive the agent that owns this conversation. Without one, entries requiring an Agent are skipped.
    ///
    /// # Arguments
    ///
    /// * `expertise` - The expertise to run. Each reference retains its source workspace.
    pub fn compose(&self, expertise: Vec<Id>) -> Llm {
        let mut query = self.selection.select("compose");
        query = query.arg("expertise", expertise);
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The model the conversation is running against, after resolving any configured default.
    pub async fn model(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("model");
        query.execute(self.graphql_client.clone()).await
    }
    /// The provider serving the model, e.g. "anthropic", "openai", "google", or "local".
    pub async fn provider(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("provider");
        query.execute(self.graphql_client.clone()).await
    }
    /// The model's total context window in tokens, or null if unknown (e.g. a local or uncatalogued model).
    pub async fn context_window(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("contextWindow");
        query.execute(self.graphql_client.clone()).await
    }
    /// The full message history, as structured messages.
    pub async fn messages(&self) -> Result<Vec<LlmMessage>, DaggerError> {
        let query = self.selection.select("messages");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| LlmMessage {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("LLMMessage"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// The message history rendered as a plain-text transcript, suitable for feeding back to an LLM (e.g. for summarization).
    pub async fn transcript(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("transcript");
        query.execute(self.graphql_client.clone()).await
    }
    /// Clear the message history, keeping only the system prompts.
    pub fn without_message_history(&self) -> Llm {
        let query = self.selection.select("withoutMessageHistory");
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Clear all system prompts.
    pub fn without_system_prompts(&self) -> Llm {
        let query = self.selection.select("withoutSystemPrompts");
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The text of the model's most recent reply.
    pub async fn last_reply(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("lastReply");
        query.execute(self.graphql_client.clone()).await
    }
    /// Bind the LLM to a workspace, exposing its modules as tools exactly as the Dagger CLI would serve them for that workspace.
    ///
    /// # Arguments
    ///
    /// * `workspace` - The workspace to work in.
    pub fn with_workspace(&self, workspace: impl IntoID<Id>) -> Llm {
        let mut query = self.selection.select("withWorkspace");
        query = query.arg_lazy(
            "workspace",
            Box::new(move || {
                let workspace = workspace.clone();
                Box::pin(async move { workspace.into_id().await.unwrap().quote() })
            }),
        );
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return the workspace the LLM is bound to.
    pub fn workspace(&self) -> Workspace {
        let query = self.selection.select("workspace");
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Discover every artifact this conversation can address, as one selection, without evaluating their values.
    /// Tool objects bound with withTools contribute their modules' artifacts, rooted at their current values: evaluating one reads the live state of the bound tools, not a fresh construction. If a module's main object is bound, only its tree is included; otherwise each bound object of that module contributes its own tree. Addresses start with the module name. These artifacts have no workspace of their own: they evaluate in the LLM's bound workspace, if any, whoever evaluates them.
    /// The workspace part is the artifacts of the workspace bound with withWorkspace, as returned by Workspace.artifacts; an LLM with no bound workspace has none. A workspace module with the same name as a module with bound tool objects is omitted: the bound tools shadow it. Unless they are only a plain construction of the module, which has no state of its own: then the workspace module's artifacts are kept instead.
    /// Tool arguments that take an address resolve it here: a DAG address to one object, or, for Artifacts and Artifact arguments, a selection filtered like filterUri.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn artifacts(&self) -> Artifacts {
        let query = self.selection.select("artifacts");
        Artifacts {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Discover every artifact this conversation can address, as one selection, without evaluating their values.
    /// Tool objects bound with withTools contribute their modules' artifacts, rooted at their current values: evaluating one reads the live state of the bound tools, not a fresh construction. If a module's main object is bound, only its tree is included; otherwise each bound object of that module contributes its own tree. Addresses start with the module name. These artifacts have no workspace of their own: they evaluate in the LLM's bound workspace, if any, whoever evaluates them.
    /// The workspace part is the artifacts of the workspace bound with withWorkspace, as returned by Workspace.artifacts; an LLM with no bound workspace has none. A workspace module with the same name as a module with bound tool objects is omitted: the bound tools shadow it. Unless they are only a plain construction of the module, which has no state of its own: then the workspace module's artifacts are kept instead.
    /// Tool arguments that take an address resolve it here: a DAG address to one object, or, for Artifacts and Artifact arguments, a selection filtered like filterUri.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn artifacts_opts<'a>(&self, opts: LlmArtifactsOpts<'a>) -> Artifacts {
        let mut query = self.selection.select("artifacts");
        if let Some(include) = opts.include {
            query = query.arg("include", include);
        }
        Artifacts {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Change the model for the rest of the conversation. The message history is preserved; the new model takes effect on the next step.
    ///
    /// # Arguments
    ///
    /// * `model` - The model to use, e.g. "claude-sonnet-4-5" or "gpt-5.4".
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_model(&self, model: impl Into<String>) -> Llm {
        let mut query = self.selection.select("withModel");
        query = query.arg("model", model.into());
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Change the model for the rest of the conversation. The message history is preserved; the new model takes effect on the next step.
    ///
    /// # Arguments
    ///
    /// * `model` - The model to use, e.g. "claude-sonnet-4-5" or "gpt-5.4".
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_model_opts<'a>(&self, model: impl Into<String>, opts: LlmWithModelOpts<'a>) -> Llm {
        let mut query = self.selection.select("withModel");
        query = query.arg("model", model.into());
        if let Some(provider) = opts.provider {
            query = query.arg("provider", provider);
        }
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Switch to the configured small model for the current provider, or that provider's recommended default. The message history is preserved; unknown providers without a small-model configuration keep their current model.
    pub fn with_small_model(&self) -> Llm {
        let query = self.selection.select("withSmallModel");
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The reasoning effort in use, e.g. "low", "medium", or "high". Empty or "none" when reasoning is disabled.
    pub async fn reasoning_effort(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("reasoningEffort");
        query.execute(self.graphql_client.clone()).await
    }
    /// Change the reasoning effort for the rest of the conversation, overriding any configured default. The message history is preserved; the new effort takes effect on the next step.
    ///
    /// # Arguments
    ///
    /// * `effort` - The reasoning effort, e.g. "low", "medium", or "high"; "none" disables reasoning. Supported levels are model-specific — some models also accept e.g. "minimal", "xhigh", or "max".
    pub fn with_reasoning_effort(&self, effort: impl Into<String>) -> Llm {
        let mut query = self.selection.select("withReasoningEffort");
        query = query.arg("effort", effort.into());
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Queue a user prompt, to be sent to the model on the next step or loop.
    ///
    /// # Arguments
    ///
    /// * `prompt` - The prompt to send
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_prompt(&self, prompt: impl Into<String>) -> Llm {
        let mut query = self.selection.select("withPrompt");
        query = query.arg("prompt", prompt.into());
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Queue a user prompt, to be sent to the model on the next step or loop.
    ///
    /// # Arguments
    ///
    /// * `prompt` - The prompt to send
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_prompt_opts(&self, prompt: impl Into<String>, opts: LlmWithPromptOpts) -> Llm {
        let mut query = self.selection.select("withPrompt");
        query = query.arg("prompt", prompt.into());
        if let Some(origin) = opts.origin {
            query = query.arg("origin", origin);
        }
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Queue one user message containing ordered text and media blocks.
    ///
    /// # Arguments
    ///
    /// * `content` - The ordered message content.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_content(&self, content: Vec<LlmContentBlockInput>) -> Llm {
        let mut query = self.selection.select("withContent");
        query = query.arg("content", content);
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Queue one user message containing ordered text and media blocks.
    ///
    /// # Arguments
    ///
    /// * `content` - The ordered message content.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_content_opts(
        &self,
        content: Vec<LlmContentBlockInput>,
        opts: LlmWithContentOpts,
    ) -> Llm {
        let mut query = self.selection.select("withContent");
        query = query.arg("content", content);
        if let Some(origin) = opts.origin {
            query = query.arg("origin", origin);
        }
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Queue an image, audio, or PDF file as one user message. Media bytes are stored in the conversation.
    ///
    /// # Arguments
    ///
    /// * `file` - The media file.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_content_file(&self, file: impl IntoID<Id>) -> Llm {
        let mut query = self.selection.select("withContentFile");
        query = query.arg_lazy(
            "file",
            Box::new(move || {
                let file = file.clone();
                Box::pin(async move { file.into_id().await.unwrap().quote() })
            }),
        );
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Queue an image, audio, or PDF file as one user message. Media bytes are stored in the conversation.
    ///
    /// # Arguments
    ///
    /// * `file` - The media file.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_content_file_opts<'a>(
        &self,
        file: impl IntoID<Id>,
        opts: LlmWithContentFileOpts<'a>,
    ) -> Llm {
        let mut query = self.selection.select("withContentFile");
        query = query.arg_lazy(
            "file",
            Box::new(move || {
                let file = file.clone();
                Box::pin(async move { file.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(mime_type) = opts.mime_type {
            query = query.arg("mimeType", mime_type);
        }
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Queue a file's contents as a user prompt, like withPrompt.
    ///
    /// # Arguments
    ///
    /// * `file` - The file to read the prompt from
    pub fn with_prompt_file(&self, file: impl IntoID<Id>) -> Llm {
        let mut query = self.selection.select("withPromptFile");
        query = query.arg_lazy(
            "file",
            Box::new(move || {
                let file = file.clone();
                Box::pin(async move { file.into_id().await.unwrap().quote() })
            }),
        );
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Add a system prompt, instructing the model across the whole conversation.
    ///
    /// # Arguments
    ///
    /// * `prompt` - The system prompt to send
    pub fn with_system_prompt(&self, prompt: impl Into<String>) -> Llm {
        let mut query = self.selection.select("withSystemPrompt");
        query = query.arg("prompt", prompt.into());
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Append an assistant response to the message history without calling the model, e.g. to reconstruct a conversation from another source.
    ///
    /// # Arguments
    ///
    /// * `content` - The response content
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_response(&self, content: Vec<LlmContentBlockInput>) -> Llm {
        let mut query = self.selection.select("withResponse");
        query = query.arg("content", content);
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Append an assistant response to the message history without calling the model, e.g. to reconstruct a conversation from another source.
    ///
    /// # Arguments
    ///
    /// * `content` - The response content
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_response_opts(
        &self,
        content: Vec<LlmContentBlockInput>,
        opts: LlmWithResponseOpts,
    ) -> Llm {
        let mut query = self.selection.select("withResponse");
        query = query.arg("content", content);
        if let Some(input_tokens) = opts.input_tokens {
            query = query.arg("inputTokens", input_tokens);
        }
        if let Some(output_tokens) = opts.output_tokens {
            query = query.arg("outputTokens", output_tokens);
        }
        if let Some(cached_token_reads) = opts.cached_token_reads {
            query = query.arg("cachedTokenReads", cached_token_reads);
        }
        if let Some(cached_token_writes) = opts.cached_token_writes {
            query = query.arg("cachedTokenWrites", cached_token_writes);
        }
        if let Some(total_tokens) = opts.total_tokens {
            query = query.arg("totalTokens", total_tokens);
        }
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Append the result of a tool call to the message history.
    ///
    /// # Arguments
    ///
    /// * `call_id` - The ID of the tool call this result responds to
    /// * `content` - Text returned by the tool, placed before blocks
    /// * `errored` - Whether the tool call resulted in an error
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_tool_result(
        &self,
        call_id: impl Into<String>,
        content: impl Into<String>,
        errored: bool,
    ) -> Llm {
        let mut query = self.selection.select("withToolResult");
        query = query.arg("callId", call_id.into());
        query = query.arg("content", content.into());
        query = query.arg("errored", errored);
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Append the result of a tool call to the message history.
    ///
    /// # Arguments
    ///
    /// * `call_id` - The ID of the tool call this result responds to
    /// * `content` - Text returned by the tool, placed before blocks
    /// * `errored` - Whether the tool call resulted in an error
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_tool_result_opts(
        &self,
        call_id: impl Into<String>,
        content: impl Into<String>,
        errored: bool,
        opts: LlmWithToolResultOpts,
    ) -> Llm {
        let mut query = self.selection.select("withToolResult");
        query = query.arg("callId", call_id.into());
        query = query.arg("content", content.into());
        query = query.arg("errored", errored);
        if let Some(blocks) = opts.blocks {
            query = query.arg("blocks", blocks);
        }
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Expose an object's methods as tools. Every eligible method of the bound object becomes a tool; a tool that returns this object's own type replaces it as the new state. Repeatable to bind several objects.
    ///
    /// # Arguments
    ///
    /// * `object` - The object whose methods become tools.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_tools(&self, object: impl IntoID<Id>) -> Llm {
        let mut query = self.selection.select("withTools");
        query = query.arg_lazy(
            "object",
            Box::new(move || {
                let object = object.clone();
                Box::pin(async move { object.into_id().await.unwrap().quote() })
            }),
        );
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Expose an object's methods as tools. Every eligible method of the bound object becomes a tool; a tool that returns this object's own type replaces it as the new state. Repeatable to bind several objects.
    ///
    /// # Arguments
    ///
    /// * `object` - The object whose methods become tools.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_tools_opts<'a>(&self, object: impl IntoID<Id>, opts: LlmWithToolsOpts<'a>) -> Llm {
        let mut query = self.selection.select("withTools");
        query = query.arg_lazy(
            "object",
            Box::new(move || {
                let object = object.clone();
                Box::pin(async move { object.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(except) = opts.except {
            query = query.arg("except", except);
        }
        if let Some(version) = opts.version {
            query = query.arg("version", version);
        }
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Add an external MCP server to the LLM
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the MCP server
    /// * `service` - The MCP service to run and communicate with over stdio
    pub fn with_mcp_server(&self, name: impl Into<String>, service: impl IntoID<Id>) -> Llm {
        let mut query = self.selection.select("withMcpServer");
        query = query.arg("name", name.into());
        query = query.arg_lazy(
            "service",
            Box::new(move || {
                let service = service.clone();
                Box::pin(async move { service.into_id().await.unwrap().quote() })
            }),
        );
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Install skills from a directory, adding them to the skills the model discovers with ListSkills and reads with ReadSkill. Each skill is a directory containing a SKILL.md with name and description frontmatter, discovered anywhere in the tree. Installed skills take precedence over skills discovered in the workspace, but cannot shadow the engine's built-in skills.
    ///
    /// # Arguments
    ///
    /// * `directory` - A directory containing skills, each a subdirectory holding a SKILL.md.
    pub fn with_skills(&self, directory: impl IntoID<Id>) -> Llm {
        let mut query = self.selection.select("withSkills");
        query = query.arg_lazy(
            "directory",
            Box::new(move || {
                let directory = directory.clone();
                Box::pin(async move { directory.into_id().await.unwrap().quote() })
            }),
        );
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The skills visible to the model, exactly as the ListSkills tool serves them: engine-embedded skills, skills installed with withSkills, and skills discovered in the workspace.
    pub async fn skills(&self) -> Result<Vec<LlmSkill>, DaggerError> {
        let query = self.selection.select("skills");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| LlmSkill {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("LLMSkill"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Force evaluation of the conversation's pending operations (prompts, steps, loops) in the engine.
    pub async fn sync(&self) -> Result<Llm, DaggerError> {
        let query = self.selection.select("sync");
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(Llm {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("LLM"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// Send the queued prompt and step the model against the available tools, until it ends its turn: a reply with no tool calls and nothing left queued.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn r#loop(&self) -> Llm {
        let query = self.selection.select("loop");
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Send the queued prompt and step the model against the available tools, until it ends its turn: a reply with no tool calls and nothing left queued.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn r#loop_opts(&self, opts: LlmLoopOpts) -> Llm {
        let mut query = self.selection.select("loop");
        if let Some(max_steps) = opts.max_steps {
            query = query.arg("maxSteps", max_steps);
        }
        if let Some(max_tokens) = opts.max_tokens {
            query = query.arg("maxTokens", max_tokens);
        }
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Advance the conversation by a single step: send the queued prompt or tool results to the model, evaluate any tool calls it makes, and queue their results. Use loop to step until the model ends its turn.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn step(&self) -> Llm {
        let query = self.selection.select("step");
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Advance the conversation by a single step: send the queued prompt or tool results to the model, evaluate any tool calls it makes, and queue their results. Use loop to step until the model ends its turn.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn step_opts(&self, opts: LlmStepOpts) -> Llm {
        let mut query = self.selection.select("step");
        if let Some(max_tokens) = opts.max_tokens {
            query = query.arg("maxTokens", max_tokens);
        }
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Spawn the conversation as an agent: a startable, addressable evaluation loop seeded with this conversation's state, tools, and workspace.
    /// Every spawn mints a unique agent instance — two spawns of an identical conversation are two distinct agents, like two calls to a process spawn. The result is pinned to the instance (via the agent lookup field), so re-loading its ID re-addresses the same agent from any request in the session.
    /// The loop is not started: the agent spends nothing until it is prompted or resumed, and any input pending on the conversation is stepped then.
    /// With a handle, spawn restores an instance instead of minting one: this conversation becomes the committed history of the agent that handle names, so prompting it continues where it left off — rebuild a conversation's ID from a trace, load it, and spawn it under the handle it belonged to. Fails if that instance already has a runtime entry in this session: a restore must happen before anything else addresses the instance, since by then it may have stepped.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn spawn(&self) -> Result<Agent, DaggerError> {
        let query = self.selection.select("spawn");
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(Agent {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Agent"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// Spawn the conversation as an agent: a startable, addressable evaluation loop seeded with this conversation's state, tools, and workspace.
    /// Every spawn mints a unique agent instance — two spawns of an identical conversation are two distinct agents, like two calls to a process spawn. The result is pinned to the instance (via the agent lookup field), so re-loading its ID re-addresses the same agent from any request in the session.
    /// The loop is not started: the agent spends nothing until it is prompted or resumed, and any input pending on the conversation is stepped then.
    /// With a handle, spawn restores an instance instead of minting one: this conversation becomes the committed history of the agent that handle names, so prompting it continues where it left off — rebuild a conversation's ID from a trace, load it, and spawn it under the handle it belonged to. Fails if that instance already has a runtime entry in this session: a restore must happen before anything else addresses the instance, since by then it may have stepped.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn spawn_opts<'a>(&self, opts: LlmSpawnOpts<'a>) -> Result<Agent, DaggerError> {
        let mut query = self.selection.select("spawn");
        if let Some(expertise) = opts.expertise {
            query = query.arg("expertise", expertise);
        }
        if let Some(name) = opts.name {
            query = query.arg("name", name);
        }
        if let Some(handle) = opts.handle {
            query = query.arg("handle", handle);
        }
        if let Some(state) = opts.state {
            query = query.arg("state", state);
        }
        if let Some(parent_handle) = opts.parent_handle {
            query = query.arg("parentHandle", parent_handle);
        }
        if let Some(error) = opts.error {
            query = query.arg("error", error);
        }
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(Agent {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Agent"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// Reconstruct a spawned agent from its runtime handle.
    /// This is the lookup spawn pins its result's identity through: the returned handle's ID is an honest, replayable chain denoting the one instance the spawn minted. It never creates an instance itself.
    ///
    /// # Arguments
    ///
    /// * `handle` - The opaque runtime handle minted by the spawn that created the agent.
    /// * `name` - The agent's display name, as recorded by the spawn.
    pub fn agent(&self, handle: impl Into<String>, name: impl Into<String>) -> Agent {
        let mut query = self.selection.select("agent");
        query = query.arg("handle", handle.into());
        query = query.arg("name", name.into());
        Agent {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Report whether anything is queued to send to the model: an unsent prompt or unevaluated tool results. When true, another step will do work; when false, the turn is complete.
    pub async fn has_pending(&self) -> Result<bool, DaggerError> {
        let query = self.selection.select("hasPending");
        query.execute(self.graphql_client.clone()).await
    }
    /// Fork the conversation, so that otherwise-identical follow-ups evaluate independently instead of deduplicating to a single cached result.
    ///
    /// # Arguments
    ///
    /// * `label` - A label distinguishing this fork from its siblings, e.g. "attempt-2" when retrying a flaky evaluation.
    pub fn fork(&self, label: impl Into<String>) -> Llm {
        let mut query = self.selection.select("fork");
        query = query.arg("label", label.into());
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Render documentation for the tools currently exposed to the model.
    pub async fn tools(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("tools");
        query.execute(self.graphql_client.clone()).await
    }
    /// The cumulative token usage, summed across every API call in the conversation.
    pub fn token_usage(&self) -> LlmTokenUsage {
        let query = self.selection.select("tokenUsage");
        LlmTokenUsage {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// estimated number of tokens currently occupying the context window; unlike tokenUsage this is not cumulative over the session
    pub async fn context_tokens(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("contextTokens");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for Llm {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
impl Syncer for Llm {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
    fn sync(&self) -> impl core::future::Future<Output = Result<Self, DaggerError>> + Send {
        let query = self.selection.select("sync");
        let proc = self.proc.clone();
        let graphql_client = self.graphql_client.clone();
        async move {
            let id: Id = query.execute(graphql_client.clone()).await?;
            Ok(Self {
                proc,
                selection: query
                    .root()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("LLM"),
                graphql_client,
            })
        }
    }
}
#[derive(Clone)]
pub struct LlmContent {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct LlmContentWithFileOpts<'a> {
    /// The media MIME type, e.g. "image/png". Inferred from the file's contents when omitted.
    #[builder(setter(into, strip_option), default)]
    pub mime_type: Option<&'a str>,
}
impl IntoID<Id> for LlmContent {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for LlmContent {
    fn graphql_type() -> &'static str {
        "LLMContent"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl LlmContent {
    /// A unique identifier for this LLMContent.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Append a block of text.
    ///
    /// # Arguments
    ///
    /// * `text` - The text.
    pub fn with_text(&self, text: impl Into<String>) -> LlmContent {
        let mut query = self.selection.select("withText");
        query = query.arg("text", text.into());
        LlmContent {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Append an image, audio, or PDF file as an inline media block. The media kind follows the MIME type.
    ///
    /// # Arguments
    ///
    /// * `file` - The media file. Its contents become the block's inline bytes.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_file(&self, file: impl IntoID<Id>) -> LlmContent {
        let mut query = self.selection.select("withFile");
        query = query.arg_lazy(
            "file",
            Box::new(move || {
                let file = file.clone();
                Box::pin(async move { file.into_id().await.unwrap().quote() })
            }),
        );
        LlmContent {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Append an image, audio, or PDF file as an inline media block. The media kind follows the MIME type.
    ///
    /// # Arguments
    ///
    /// * `file` - The media file. Its contents become the block's inline bytes.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_file_opts<'a>(
        &self,
        file: impl IntoID<Id>,
        opts: LlmContentWithFileOpts<'a>,
    ) -> LlmContent {
        let mut query = self.selection.select("withFile");
        query = query.arg_lazy(
            "file",
            Box::new(move || {
                let file = file.clone();
                Box::pin(async move { file.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(mime_type) = opts.mime_type {
            query = query.arg("mimeType", mime_type);
        }
        LlmContent {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Append image, audio, or PDF bytes as an inline media block. The media kind follows the MIME type.
    /// Prefer withFile for anything but small payloads: the bytes become part of the content's identity, so they travel with every reference to it.
    ///
    /// # Arguments
    ///
    /// * `data` - The media bytes.
    /// * `mime_type` - The media MIME type, e.g. "image/png".
    pub fn with_data(&self, data: Bytes, mime_type: impl Into<String>) -> LlmContent {
        let mut query = self.selection.select("withData");
        query = query.arg("data", data);
        query = query.arg("mimeType", mime_type.into());
        LlmContent {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The ordered text and media blocks.
    pub async fn blocks(&self) -> Result<Vec<LlmContentBlock>, DaggerError> {
        let query = self.selection.select("blocks");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| LlmContentBlock {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("LLMContentBlock"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
}
impl Node for LlmContent {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct LlmContentBlock {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for LlmContentBlock {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for LlmContentBlock {
    fn graphql_type() -> &'static str {
        "LLMContentBlock"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl LlmContentBlock {
    /// A unique identifier for this LLMContentBlock.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The kind of content block, which determines the other populated fields.
    pub async fn kind(&self) -> Result<LlmContentBlockKind, DaggerError> {
        let query = self.selection.select("kind");
        query.execute(self.graphql_client.clone()).await
    }
    /// Text content (for TEXT, THINKING, or TOOL_RESULT kinds).
    pub async fn text(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("text");
        query.execute(self.graphql_client.clone()).await
    }
    /// The unique ID of a tool call (for TOOL_CALL or TOOL_RESULT kinds).
    pub async fn call_id(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("callId");
        query.execute(self.graphql_client.clone()).await
    }
    /// The name of the tool called (for TOOL_CALL kind).
    pub async fn tool_name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("toolName");
        query.execute(self.graphql_client.clone()).await
    }
    /// The arguments passed to the tool, JSON-encoded (for TOOL_CALL kind).
    pub async fn arguments(&self) -> Result<Json, DaggerError> {
        let query = self.selection.select("arguments");
        query.execute(self.graphql_client.clone()).await
    }
    /// Whether the tool call resulted in an error (for TOOL_RESULT kind).
    pub async fn errored(&self) -> Result<bool, DaggerError> {
        let query = self.selection.select("errored");
        query.execute(self.graphql_client.clone()).await
    }
    /// The media MIME type (for IMAGE, AUDIO, or DOCUMENT kinds).
    pub async fn mime_type(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("mimeType");
        query.execute(self.graphql_client.clone()).await
    }
    /// The media bytes (for IMAGE, AUDIO, or DOCUMENT kinds).
    pub async fn data(&self) -> Result<Bytes, DaggerError> {
        let query = self.selection.select("data");
        query.execute(self.graphql_client.clone()).await
    }
    /// Ordered content returned by a tool, following any text (for TOOL_RESULT kind).
    pub async fn content(&self) -> Result<Vec<LlmContentBlock>, DaggerError> {
        let query = self.selection.select("content");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| LlmContentBlock {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("LLMContentBlock"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Provider-specific opaque data (e.g. Anthropic thinking signature). Preserve it when reconstructing a conversation.
    pub async fn signature(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("signature");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for LlmContentBlock {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct LlmMessage {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for LlmMessage {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for LlmMessage {
    fn graphql_type() -> &'static str {
        "LLMMessage"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl LlmMessage {
    /// A unique identifier for this LLMMessage.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Who put this message on the record, when it arrived through an agent mailbox.
    /// Null for the user's own prompts and for everything the model or tools produced.
    pub async fn origin(&self) -> Result<Option<LlmMessageOrigin>, DaggerError> {
        let query = self.selection.select("origin");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| LlmMessageOrigin {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("LLMMessageOrigin"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// The role that produced this message.
    pub async fn role(&self) -> Result<LlmMessageRole, DaggerError> {
        let query = self.selection.select("role");
        query.execute(self.graphql_client.clone()).await
    }
    /// The message's content blocks, in the order the model produced them.
    pub async fn content(&self) -> Result<Vec<LlmContentBlock>, DaggerError> {
        let query = self.selection.select("content");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| LlmContentBlock {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("LLMContentBlock"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Token usage reported by the provider for the API call that produced this message; all zeros except on assistant responses.
    pub fn token_usage(&self) -> LlmTokenUsage {
        let query = self.selection.select("tokenUsage");
        LlmTokenUsage {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for LlmMessage {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct LlmMessageOrigin {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for LlmMessageOrigin {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for LlmMessageOrigin {
    fn graphql_type() -> &'static str {
        "LLMMessageOrigin"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl LlmMessageOrigin {
    /// A unique identifier for this LLMMessageOrigin.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Who put this message on the record.
    pub async fn kind(&self) -> Result<LlmMessageOriginKind, DaggerError> {
        let query = self.selection.select("kind");
        query.execute(self.graphql_client.clone()).await
    }
    /// The display name of the sending agent (for AGENT origins) or the observed agent (for EVENT origins).
    pub async fn agent_name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("agentName");
        query.execute(self.graphql_client.clone()).await
    }
    /// The message's short ref within the receiving agent's runtime, e.g. "#3": the deterministic token replies name (send's replyTo) and the message lookup takes.
    pub async fn r#ref(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("ref");
        query.execute(self.graphql_client.clone()).await
    }
    /// The ref of the message this one answers, in the sender's own runtime, if any.
    pub async fn reply_to(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("replyTo");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for LlmMessageOrigin {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct LlmSkill {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for LlmSkill {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for LlmSkill {
    fn graphql_type() -> &'static str {
        "LLMSkill"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl LlmSkill {
    /// A unique identifier for this LLMSkill.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The skill name, as passed to ReadSkill.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// The one-line description from the SKILL.md frontmatter.
    pub async fn description(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("description");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for LlmSkill {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct LlmTokenUsage {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for LlmTokenUsage {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for LlmTokenUsage {
    fn graphql_type() -> &'static str {
        "LLMTokenUsage"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl LlmTokenUsage {
    /// A unique identifier for this LLMTokenUsage.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Uncached input tokens sent to the model.
    pub async fn input_tokens(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("inputTokens");
        query.execute(self.graphql_client.clone()).await
    }
    /// Tokens received from the model, including text and tool calls.
    pub async fn output_tokens(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("outputTokens");
        query.execute(self.graphql_client.clone()).await
    }
    /// Input tokens served from the provider's prompt cache.
    pub async fn cached_token_reads(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("cachedTokenReads");
        query.execute(self.graphql_client.clone()).await
    }
    /// Input tokens written to the provider's prompt cache.
    pub async fn cached_token_writes(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("cachedTokenWrites");
        query.execute(self.graphql_client.clone()).await
    }
    /// Total tokens consumed, as reported by the provider.
    pub async fn total_tokens(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("totalTokens");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for LlmTokenUsage {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Label {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for Label {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Label {
    fn graphql_type() -> &'static str {
        "Label"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Label {
    /// A unique identifier for this Label.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The label name.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// The label value.
    pub async fn value(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("value");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for Label {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct ListTypeDef {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for ListTypeDef {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for ListTypeDef {
    fn graphql_type() -> &'static str {
        "ListTypeDef"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl ListTypeDef {
    /// A unique identifier for this ListTypeDef.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The type of the elements in the list.
    pub fn element_type_def(&self) -> TypeDef {
        let query = self.selection.select("elementTypeDef");
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for ListTypeDef {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct MacContainer {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct MacContainerWithServiceEndpointVariableOpts<'a> {
    /// URL scheme, for example tcp or http. An empty scheme returns host:port.
    #[builder(setter(into, strip_option), default)]
    pub scheme: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct MacContainerWithExecOpts {
    /// Omit the nested Dagger session and its CLI. By default the VM can call the parent Dagger engine.
    #[builder(setter(into, strip_option), default)]
    pub disable_dagger_in_dagger: Option<bool>,
    /// Run even if Dagger has a cached result for these inputs.
    #[builder(setter(into, strip_option), default)]
    pub no_cache: Option<bool>,
    /// Command timeout in seconds. Zero selects the default of 1800 seconds. Maximum 7200.
    #[builder(setter(into, strip_option), default)]
    pub timeout_seconds: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct MacContainerWithSystemExecOpts {
    /// Omit the nested Dagger session and its CLI. By default the VM can call the parent Dagger engine.
    #[builder(setter(into, strip_option), default)]
    pub disable_dagger_in_dagger: Option<bool>,
    /// Run even if Dagger has a cached result for these inputs.
    #[builder(setter(into, strip_option), default)]
    pub no_cache: Option<bool>,
    /// Command timeout in seconds. Zero selects the default of 1800 seconds. Maximum 7200.
    #[builder(setter(into, strip_option), default)]
    pub timeout_seconds: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct MacContainerTerminalOpts<'a> {
    /// Executable and arguments for the interactive session. An empty list opens /bin/zsh.
    #[builder(setter(into, strip_option), default)]
    pub cmd: Option<Vec<&'a str>>,
    /// Omit the nested Dagger session and its CLI. By default the VM can call the parent Dagger engine.
    #[builder(setter(into, strip_option), default)]
    pub disable_dagger_in_dagger: Option<bool>,
}
impl IntoID<Id> for MacContainer {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for MacContainer {
    fn graphql_type() -> &'static str {
        "MacContainer"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl MacContainer {
    /// A unique identifier for this MacContainer.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Copy the contents of a Dagger directory into the Mac filesystem. Entries at other paths are preserved.
    ///
    /// # Arguments
    ///
    /// * `path` - Destination relative to the working directory, or an absolute VM path. Paths outside the workspace change the VM filesystem.
    /// * `directory` - Directory whose contents to copy.
    pub fn with_directory(
        &self,
        path: impl Into<String>,
        directory: impl IntoID<Id>,
    ) -> MacContainer {
        let mut query = self.selection.select("withDirectory");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "directory",
            Box::new(move || {
                let directory = directory.clone();
                Box::pin(async move { directory.into_id().await.unwrap().quote() })
            }),
        );
        MacContainer {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Copy a Dagger file into the Mac filesystem. Include the filename in the destination.
    ///
    /// # Arguments
    ///
    /// * `path` - Destination relative to the working directory, or an absolute VM path. Paths outside the workspace change the VM filesystem.
    /// * `file` - File whose contents to copy.
    pub fn with_file(&self, path: impl Into<String>, file: impl IntoID<Id>) -> MacContainer {
        let mut query = self.selection.select("withFile");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "file",
            Box::new(move || {
                let file = file.clone();
                Box::pin(async move { file.into_id().await.unwrap().quote() })
            }),
        );
        MacContainer {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Set the working directory for later commands, terminals, and path arguments. It starts at the workspace root.
    ///
    /// # Arguments
    ///
    /// * `path` - Absolute VM path or path relative to the current working directory. Missing workspace directories are created.
    pub fn with_workdir(&self, path: impl Into<String>) -> MacContainer {
        let mut query = self.selection.select("withWorkdir");
        query = query.arg("path", path.into());
        MacContainer {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Set a literal environment variable for later commands and terminals. Replaces any previous setting for this name.
    ///
    /// # Arguments
    ///
    /// * `name` - Environment variable name, for example HOME. Use letters, digits, and underscores, starting with a letter or underscore.
    /// * `value` - Literal value. Use withSecretVariable for credentials.
    pub fn with_env_variable(
        &self,
        name: impl Into<String>,
        value: impl Into<String>,
    ) -> MacContainer {
        let mut query = self.selection.select("withEnvVariable");
        query = query.arg("name", name.into());
        query = query.arg("value", value.into());
        MacContainer {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Bind a service for later commands. Use withServiceEndpointVariable to give a command its VM address and allocated TCP port. Service bindings bypass command result caching.
    ///
    /// # Arguments
    ///
    /// * `alias` - Hostname in the VM for the service. An empty alias uses the service hostname. Binding the same alias again replaces its target.
    /// * `service` - Dagger service with at least one exposed TCP port. If using host.tunnel elsewhere, pass the original service here.
    pub fn with_service_binding(
        &self,
        alias: impl Into<String>,
        service: impl IntoID<Id>,
    ) -> MacContainer {
        let mut query = self.selection.select("withServiceBinding");
        query = query.arg("alias", alias.into());
        query = query.arg_lazy(
            "service",
            Box::new(move || {
                let service = service.clone();
                Box::pin(async move { service.into_id().await.unwrap().quote() })
            }),
        );
        MacContainer {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Set a command variable to a bound service endpoint. Each command gets its own listener port. For a Docker client, use name DOCKER_HOST, alias docker, port 2375, and scheme tcp.
    ///
    /// # Arguments
    ///
    /// * `name` - Environment variable name, for example HOME. Use letters, digits, and underscores, starting with a letter or underscore.
    /// * `alias` - Name of the service binding in this container, or its bound hostname.
    /// * `port` - Exposed TCP port on the service. Read the allocated VM port from the variable at runtime.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_service_endpoint_variable(
        &self,
        name: impl Into<String>,
        alias: impl Into<String>,
        port: isize,
    ) -> MacContainer {
        let mut query = self.selection.select("withServiceEndpointVariable");
        query = query.arg("name", name.into());
        query = query.arg("alias", alias.into());
        query = query.arg("port", port);
        MacContainer {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Set a command variable to a bound service endpoint. Each command gets its own listener port. For a Docker client, use name DOCKER_HOST, alias docker, port 2375, and scheme tcp.
    ///
    /// # Arguments
    ///
    /// * `name` - Environment variable name, for example HOME. Use letters, digits, and underscores, starting with a letter or underscore.
    /// * `alias` - Name of the service binding in this container, or its bound hostname.
    /// * `port` - Exposed TCP port on the service. Read the allocated VM port from the variable at runtime.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_service_endpoint_variable_opts<'a>(
        &self,
        name: impl Into<String>,
        alias: impl Into<String>,
        port: isize,
        opts: MacContainerWithServiceEndpointVariableOpts<'a>,
    ) -> MacContainer {
        let mut query = self.selection.select("withServiceEndpointVariable");
        query = query.arg("name", name.into());
        query = query.arg("alias", alias.into());
        query = query.arg("port", port);
        if let Some(scheme) = opts.scheme {
            query = query.arg("scheme", scheme);
        }
        MacContainer {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Pass a secret to later withExec commands as an environment variable. A terminal omits secret variables.
    ///
    /// # Arguments
    ///
    /// * `name` - Environment variable name, for example HOME. Use letters, digits, and underscores, starting with a letter or underscore.
    /// * `secret` - Secret whose value the command receives.
    pub fn with_secret_variable(
        &self,
        name: impl Into<String>,
        secret: impl IntoID<Id>,
    ) -> MacContainer {
        let mut query = self.selection.select("withSecretVariable");
        query = query.arg("name", name.into());
        query = query.arg_lazy(
            "secret",
            Box::new(move || {
                let secret = secret.clone();
                Box::pin(async move { secret.into_id().await.unwrap().quote() })
            }),
        );
        MacContainer {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Run a command as the unprivileged VM user in the working directory. Keep changes to the workspace and discard other VM changes. Eligible commands can share a VM. Use TMPDIR for temporary files.
    ///
    /// # Arguments
    ///
    /// * `args` - Executable and arguments. Use an explicit shell such as /bin/sh -c for pipes or variable expansion.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_exec(&self, args: Vec<impl Into<String>>) -> MacContainer {
        let mut query = self.selection.select("withExec");
        query = query.arg(
            "args",
            args.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        MacContainer {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Run a command as the unprivileged VM user in the working directory. Keep changes to the workspace and discard other VM changes. Eligible commands can share a VM. Use TMPDIR for temporary files.
    ///
    /// # Arguments
    ///
    /// * `args` - Executable and arguments. Use an explicit shell such as /bin/sh -c for pipes or variable expansion.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_exec_opts(
        &self,
        args: Vec<impl Into<String>>,
        opts: MacContainerWithExecOpts,
    ) -> MacContainer {
        let mut query = self.selection.select("withExec");
        query = query.arg(
            "args",
            args.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        if let Some(no_cache) = opts.no_cache {
            query = query.arg("noCache", no_cache);
        }
        if let Some(timeout_seconds) = opts.timeout_seconds {
            query = query.arg("timeoutSeconds", timeout_seconds);
        }
        if let Some(disable_dagger_in_dagger) = opts.disable_dagger_in_dagger {
            query = query.arg("disableDaggerInDagger", disable_dagger_in_dagger);
        }
        MacContainer {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Run a command as root inside a private VM in the working directory. Keep workspace and VM filesystem changes. Requires a provider that permits root and VM state capture. Secret variables are not supported.
    ///
    /// # Arguments
    ///
    /// * `args` - Executable and arguments. Use an explicit shell such as /bin/sh -c for pipes or variable expansion.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_system_exec(&self, args: Vec<impl Into<String>>) -> MacContainer {
        let mut query = self.selection.select("withSystemExec");
        query = query.arg(
            "args",
            args.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        MacContainer {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Run a command as root inside a private VM in the working directory. Keep workspace and VM filesystem changes. Requires a provider that permits root and VM state capture. Secret variables are not supported.
    ///
    /// # Arguments
    ///
    /// * `args` - Executable and arguments. Use an explicit shell such as /bin/sh -c for pipes or variable expansion.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_system_exec_opts(
        &self,
        args: Vec<impl Into<String>>,
        opts: MacContainerWithSystemExecOpts,
    ) -> MacContainer {
        let mut query = self.selection.select("withSystemExec");
        query = query.arg(
            "args",
            args.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        if let Some(no_cache) = opts.no_cache {
            query = query.arg("noCache", no_cache);
        }
        if let Some(timeout_seconds) = opts.timeout_seconds {
            query = query.arg("timeoutSeconds", timeout_seconds);
        }
        if let Some(disable_dagger_in_dagger) = opts.disable_dagger_in_dagger {
            query = query.arg("disableDaggerInDagger", disable_dagger_in_dagger);
        }
        MacContainer {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Evaluate pending commands and validate staged files. Return this container, or the first error.
    pub fn sync(&self) -> MacContainer {
        let query = self.selection.select("sync");
        MacContainer {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Open an interactive shell in the working directory. Edits are discarded on exit. Bound services and their endpoint variables are available. Secret variables are omitted.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn terminal(&self) -> MacContainer {
        let query = self.selection.select("terminal");
        MacContainer {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Open an interactive shell in the working directory. Edits are discarded on exit. Bound services and their endpoint variables are available. Secret variables are omitted.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn terminal_opts<'a>(&self, opts: MacContainerTerminalOpts<'a>) -> MacContainer {
        let mut query = self.selection.select("terminal");
        if let Some(cmd) = opts.cmd {
            query = query.arg("cmd", cmd);
        }
        if let Some(disable_dagger_in_dagger) = opts.disable_dagger_in_dagger {
            query = query.arg("disableDaggerInDagger", disable_dagger_in_dagger);
        }
        MacContainer {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return the macOS desktop as a VNC service on TCP port 5900. Tunnel it to connect a VNC viewer. Desktop edits are discarded when the service stops. Requires a container without service bindings.
    pub fn desktop(&self) -> Service {
        let query = self.selection.select("desktop");
        Service {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Read a directory from the resulting Mac filesystem as a Dagger Directory. Use . for the working directory.
    ///
    /// # Arguments
    ///
    /// * `path` - Path relative to the working directory, or an absolute VM path.
    pub fn directory(&self, path: impl Into<String>) -> Directory {
        let mut query = self.selection.select("directory");
        query = query.arg("path", path.into());
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Read a file from the resulting Mac filesystem as a Dagger File for export or use by another module.
    ///
    /// # Arguments
    ///
    /// * `path` - Path relative to the working directory, or an absolute VM path.
    pub fn file(&self, path: impl Into<String>) -> File {
        let mut query = self.selection.select("file");
        query = query.arg("path", path.into());
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Read standard output from the last command. Fails if no command has run.
    pub async fn stdout(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("stdout");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for MacContainer {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct MacProvider {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for MacProvider {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for MacProvider {
    fn graphql_type() -> &'static str {
        "MacProvider"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl MacProvider {
    /// A unique identifier for this MacProvider.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The dedicated execution socket of a host Mac provider. Custom providers cannot expose their underlying socket.
    pub fn socket(&self) -> Socket {
        let query = self.selection.select("socket");
        Socket {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for MacProvider {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Module {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ModuleServeOpts {
    /// Compatibility alias for main.
    #[builder(setter(into, strip_option), default)]
    pub entrypoint: Option<bool>,
    /// Expose the dependencies of this module to the client
    #[builder(setter(into, strip_option), default)]
    pub include_dependencies: Option<bool>,
    /// Install the module as the workspace main, promoting its main-object methods onto the Query root
    #[builder(setter(into, strip_option), default)]
    pub main: Option<bool>,
}
impl IntoID<Id> for Module {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Module {
    fn graphql_type() -> &'static str {
        "Module"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Module {
    /// A unique identifier for this Module.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The source used to resolve contextual files and directories, when different from source.
    pub async fn context_source(&self) -> Result<Option<ModuleSource>, DaggerError> {
        let query = self.selection.select("contextSource");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| ModuleSource {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("ModuleSource"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// Forces evaluation of the module, including any loading into the engine and associated validation.
    pub async fn sync(&self) -> Result<Module, DaggerError> {
        let query = self.selection.select("sync");
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(Module {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Module"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// The dependencies of the module.
    pub async fn dependencies(&self) -> Result<Vec<Module>, DaggerError> {
        let query = self.selection.select("dependencies");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| Module {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("Module"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// The introspection schema JSON file for this module.
    /// This file represents the schema visible to the module's source code, including all core types and those from the dependencies.
    /// Note: this is in the context of a module, so some core types may be hidden.
    pub fn introspection_schema_json(&self) -> File {
        let query = self.selection.select("introspectionSchemaJson");
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The generated files and directories made on top of the module source's context directory.
    pub fn generated_context_directory(&self) -> Directory {
        let query = self.selection.select("generatedContextDirectory");
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// User-defined default values, loaded from local .env files.
    pub fn user_defaults(&self) -> EnvFile {
        let query = self.selection.select("userDefaults");
        EnvFile {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves the module with the given description
    ///
    /// # Arguments
    ///
    /// * `description` - The description to set
    pub fn with_description(&self, description: impl Into<String>) -> Module {
        let mut query = self.selection.select("withDescription");
        query = query.arg("description", description.into());
        Module {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// This module plus the given Object type and associated functions.
    pub fn with_object(&self, object: impl IntoID<Id>) -> Module {
        let mut query = self.selection.select("withObject");
        query = query.arg_lazy(
            "object",
            Box::new(move || {
                let object = object.clone();
                Box::pin(async move { object.into_id().await.unwrap().quote() })
            }),
        );
        Module {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// This module plus the given Interface type and associated functions
    pub fn with_interface(&self, iface: impl IntoID<Id>) -> Module {
        let mut query = self.selection.select("withInterface");
        query = query.arg_lazy(
            "iface",
            Box::new(move || {
                let iface = iface.clone();
                Box::pin(async move { iface.into_id().await.unwrap().quote() })
            }),
        );
        Module {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// This module plus the given Enum type and associated values
    pub fn with_enum(&self, r#enum: impl IntoID<Id>) -> Module {
        let mut query = self.selection.select("withEnum");
        query = query.arg_lazy(
            "enum",
            Box::new(move || {
                let r#enum = r#enum.clone();
                Box::pin(async move { r#enum.into_id().await.unwrap().quote() })
            }),
        );
        Module {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The container that runs the module's entrypoint. It will fail to execute if the module doesn't compile.
    pub async fn runtime(&self) -> Result<Option<Container>, DaggerError> {
        let query = self.selection.select("runtime");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| Container {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Container"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// Serve a module's API in the current session.
    /// Note: this can only be called once per session. In the future, it could return a stream or service to remove the side effect.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn serve(&self) -> Result<Void, DaggerError> {
        let query = self.selection.select("serve");
        query.execute(self.graphql_client.clone()).await
    }
    /// Serve a module's API in the current session.
    /// Note: this can only be called once per session. In the future, it could return a stream or service to remove the side effect.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn serve_opts(&self, opts: ModuleServeOpts) -> Result<Void, DaggerError> {
        let mut query = self.selection.select("serve");
        if let Some(include_dependencies) = opts.include_dependencies {
            query = query.arg("includeDependencies", include_dependencies);
        }
        if let Some(main) = opts.main {
            query = query.arg("main", main);
        }
        if let Some(entrypoint) = opts.entrypoint {
            query = query.arg("entrypoint", entrypoint);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// The source for the module.
    pub async fn source(&self) -> Result<Option<ModuleSource>, DaggerError> {
        let query = self.selection.select("source");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| ModuleSource {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("ModuleSource"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// The name of the module
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// The SDK config used by this module.
    pub async fn sdk(&self) -> Result<Option<SdkConfig>, DaggerError> {
        let query = self.selection.select("sdk");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| SdkConfig {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("SDKConfig"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// The doc string of the module, if any
    pub async fn description(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("description");
        query.execute(self.graphql_client.clone()).await
    }
    /// Objects served by this module.
    pub async fn objects(&self) -> Result<Vec<TypeDef>, DaggerError> {
        let query = self.selection.select("objects");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| TypeDef {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("TypeDef"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Interfaces served by this module.
    pub async fn interfaces(&self) -> Result<Vec<TypeDef>, DaggerError> {
        let query = self.selection.select("interfaces");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| TypeDef {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("TypeDef"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Enumerations served by this module.
    pub async fn enums(&self) -> Result<Vec<TypeDef>, DaggerError> {
        let query = self.selection.select("enums");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| TypeDef {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("TypeDef"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
}
impl Node for Module {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
impl Syncer for Module {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
    fn sync(&self) -> impl core::future::Future<Output = Result<Self, DaggerError>> + Send {
        let query = self.selection.select("sync");
        let proc = self.proc.clone();
        let graphql_client = self.graphql_client.clone();
        async move {
            let id: Id = query.execute(graphql_client.clone()).await?;
            Ok(Self {
                proc,
                selection: query
                    .root()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("Module"),
                graphql_client,
            })
        }
    }
}
#[derive(Clone)]
pub struct ModuleConfigClient {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for ModuleConfigClient {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for ModuleConfigClient {
    fn graphql_type() -> &'static str {
        "ModuleConfigClient"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl ModuleConfigClient {
    /// A unique identifier for this ModuleConfigClient.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The generator to use
    pub async fn generator(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("generator");
        query.execute(self.graphql_client.clone()).await
    }
    /// The directory the client is generated in.
    pub async fn directory(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("directory");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for ModuleConfigClient {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct ModuleNaming {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for ModuleNaming {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for ModuleNaming {
    fn graphql_type() -> &'static str {
        "ModuleNaming"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl ModuleNaming {
    /// A unique identifier for this ModuleNaming.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The normalized engine version whose naming rules name the module.
    pub async fn version(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("version");
        query.execute(self.graphql_client.clone()).await
    }
    /// The module's name, which namespaces its types.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// The module's original name, which its main object and namespaced type names are spelled after. It differs from name when the module is loaded under another name, as a dependency alias.
    pub async fn original_name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("originalName");
        query.execute(self.graphql_client.clone()).await
    }
    /// The schema names of objects, interfaces and enums this module declares, as the engine installs them: namespaced under the module's name, in input order.
    /// A name is prefixed with the module's name unless it already starts with the module's name on a word boundary. With the engine's identifier naming rules: HttpClient in module my-mod is MyModHTTPClient; Postman in module post is PostPostman, while PostMan stays PostMan; K8STools in module k8s-tools is K8sTools, the module's own name. With the legacy strcase rules, HttpClient in module my-mod is MyModHttpClient.
    /// Errors on a name the module's naming rules can't parse (non-ASCII, no letters or digits, or over 256 bytes). The legacy rules name anything.
    ///
    /// # Arguments
    ///
    /// * `names` - The type names as the module's source declares them.
    pub async fn type_names(
        &self,
        names: Vec<impl Into<String>>,
    ) -> Result<Vec<String>, DaggerError> {
        let mut query = self.selection.select("typeNames");
        query = query.arg(
            "names",
            names.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        query.execute(self.graphql_client.clone()).await
    }
    /// The schema names of functions, object fields and function arguments this module declares, including interface functions and their arguments, in input order.
    /// With the engine's identifier naming rules, acronyms are written like words: getURL is getUrl, baseURL is baseUrl, HTTPClient is httpClient. With the legacy strcase rules, HTTPClient is httpclient and e2eTest is e2ETest.
    /// Errors on a name the module's naming rules can't parse (non-ASCII, no letters or digits, or over 256 bytes). The legacy rules name anything.
    ///
    /// # Arguments
    ///
    /// * `names` - The function, field and argument names as the module's source declares them.
    pub async fn field_names(
        &self,
        names: Vec<impl Into<String>>,
    ) -> Result<Vec<String>, DaggerError> {
        let mut query = self.selection.select("fieldNames");
        query = query.arg(
            "names",
            names.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        query.execute(self.graphql_client.clone()).await
    }
    /// The schema names of enum members this module declares, in input order: SCREAMING_SNAKE_CASE.
    /// A name already written in GraphQL's enum member convention (HTTP2, P_256) is kept as it is. With the engine's identifier naming rules, Arm64 is ARM64 and GitHub is GITHUB; with the legacy strcase rules, Arm64 is ARM_64.
    /// Errors on a name the module's naming rules can't parse (non-ASCII, no letters or digits, or over 256 bytes). The legacy rules name anything.
    ///
    /// # Arguments
    ///
    /// * `names` - The enum member names as the module's source declares them.
    pub async fn enum_member_names(
        &self,
        names: Vec<impl Into<String>>,
    ) -> Result<Vec<String>, DaggerError> {
        let mut query = self.selection.select("enumMemberNames");
        query = query.arg(
            "names",
            names.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        query.execute(self.graphql_client.clone()).await
    }
    /// Which of the candidates, the names of objects this module declares, the engine takes as the module's main object; null if none.
    /// The engine finds the main object by the module's name, in any casing: the first candidate, in input order, whose name normalizes to the same type name as the module's, or is spelled as that type name already (K8STools for module k8s-tools, by either rules: strcase spells k8s-tools K8STools, though it would normalize K8STools again to K8Stools). Failing that, with the engine's identifier naming rules only, the only candidate spelled the same once lowercased without word boundaries (Sha256Sum for module sha256sum); several such candidates are ambiguous, and give null.
    /// Errors on a name the module's naming rules can't parse (non-ASCII, no letters or digits, or over 256 bytes). The legacy rules name anything.
    ///
    /// # Arguments
    ///
    /// * `candidates` - The object names as the module's source declares them.
    pub async fn main_object(
        &self,
        candidates: Vec<impl Into<String>>,
    ) -> Result<String, DaggerError> {
        let mut query = self.selection.select("mainObject");
        query = query.arg(
            "candidates",
            candidates
                .into_iter()
                .map(|i| i.into())
                .collect::<Vec<String>>(),
        );
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for ModuleNaming {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct ModuleSource {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ModuleSourceClientSchemaIntrospectionJsonOpts<'a> {
    /// The engine version of the client the schema is generated for, e.g. the engineVersion of the module that depends on this one: core is described as that client sees it, capped at this engine's version.
    /// This module is still loaded at the engine version it declares, and so named by its own naming rules, as the engine serves it to such a client. Defaults to this module's own engine version.
    /// Use this rather than withEngineVersion, which makes this module declare another version and so changes its names.
    #[builder(setter(into, strip_option), default)]
    pub client_version: Option<&'a str>,
}
impl IntoID<Id> for ModuleSource {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for ModuleSource {
    fn graphql_type() -> &'static str {
        "ModuleSource"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl ModuleSource {
    /// A unique identifier for this ModuleSource.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Forces evaluation of the module source, including any loading into the engine and associated validation.
    pub async fn sync(&self) -> Result<ModuleSource, DaggerError> {
        let query = self.selection.select("sync");
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(ModuleSource {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("ModuleSource"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// The path to the directory containing the module's source code, relative to the context directory.
    pub async fn source_subpath(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("sourceSubpath");
        query.execute(self.graphql_client.clone()).await
    }
    /// The original subpath used when instantiating this module source, relative to the context directory.
    pub async fn original_subpath(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("originalSubpath");
        query.execute(self.graphql_client.clone()).await
    }
    /// User-defined defaults read from local .env files
    pub fn user_defaults(&self) -> EnvFile {
        let query = self.selection.select("userDefaults");
        EnvFile {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// A content-hash of the module source. Module sources with the same digest will output the same generated context and convert into the same module instance.
    pub async fn digest(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("digest");
        query.execute(self.graphql_client.clone()).await
    }
    /// Update the module source with a new source subpath.
    ///
    /// # Arguments
    ///
    /// * `path` - The path to set as the source subpath. Must be relative to the module source's source root directory.
    pub fn with_source_subpath(&self, path: impl Into<String>) -> ModuleSource {
        let mut query = self.selection.select("withSourceSubpath");
        query = query.arg("path", path.into());
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Update the module source with a new name.
    ///
    /// # Arguments
    ///
    /// * `name` - The name to set.
    pub fn with_name(&self, name: impl Into<String>) -> ModuleSource {
        let mut query = self.selection.select("withName");
        query = query.arg("name", name.into());
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Update the module source with additional include patterns for files+directories from its context that are required for building it
    ///
    /// # Arguments
    ///
    /// * `patterns` - The new additional include patterns.
    pub fn with_includes(&self, patterns: Vec<impl Into<String>>) -> ModuleSource {
        let mut query = self.selection.select("withIncludes");
        query = query.arg(
            "patterns",
            patterns
                .into_iter()
                .map(|i| i.into())
                .collect::<Vec<String>>(),
        );
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Update the module source with a new SDK.
    ///
    /// # Arguments
    ///
    /// * `source` - The SDK source to set.
    pub fn with_sdk(&self, source: impl Into<String>) -> ModuleSource {
        let mut query = self.selection.select("withSdk");
        query = query.arg("source", source.into());
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Upgrade the engine version of the module to the given value.
    ///
    /// # Arguments
    ///
    /// * `version` - The engine version to upgrade to.
    pub fn with_engine_version(&self, version: impl Into<String>) -> ModuleSource {
        let mut query = self.selection.select("withEngineVersion");
        query = query.arg("version", version.into());
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Append the provided dependencies to the module source's dependency list.
    ///
    /// # Arguments
    ///
    /// * `dependencies` - The dependencies to append.
    pub fn with_dependencies(&self, dependencies: Vec<Id>) -> ModuleSource {
        let mut query = self.selection.select("withDependencies");
        query = query.arg("dependencies", dependencies);
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Update one or more module dependencies.
    ///
    /// # Arguments
    ///
    /// * `dependencies` - The dependencies to update.
    pub fn with_update_dependencies(&self, dependencies: Vec<impl Into<String>>) -> ModuleSource {
        let mut query = self.selection.select("withUpdateDependencies");
        query = query.arg(
            "dependencies",
            dependencies
                .into_iter()
                .map(|i| i.into())
                .collect::<Vec<String>>(),
        );
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Remove the provided dependencies from the module source's dependency list.
    ///
    /// # Arguments
    ///
    /// * `dependencies` - The dependencies to remove.
    pub fn without_dependencies(&self, dependencies: Vec<impl Into<String>>) -> ModuleSource {
        let mut query = self.selection.select("withoutDependencies");
        query = query.arg(
            "dependencies",
            dependencies
                .into_iter()
                .map(|i| i.into())
                .collect::<Vec<String>>(),
        );
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Set a blueprint for the module source.
    ///
    /// # Arguments
    ///
    /// * `blueprint` - The blueprint module to set.
    pub fn with_blueprint(&self, blueprint: impl IntoID<Id>) -> ModuleSource {
        let mut query = self.selection.select("withBlueprint");
        query = query.arg_lazy(
            "blueprint",
            Box::new(move || {
                let blueprint = blueprint.clone();
                Box::pin(async move { blueprint.into_id().await.unwrap().quote() })
            }),
        );
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Add toolchains to the module source.
    ///
    /// # Arguments
    ///
    /// * `toolchains` - The toolchain modules to add.
    pub fn with_toolchains(&self, toolchains: Vec<Id>) -> ModuleSource {
        let mut query = self.selection.select("withToolchains");
        query = query.arg("toolchains", toolchains);
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Update one or more toolchains.
    ///
    /// # Arguments
    ///
    /// * `toolchains` - The toolchains to update.
    pub fn with_update_toolchains(&self, toolchains: Vec<impl Into<String>>) -> ModuleSource {
        let mut query = self.selection.select("withUpdateToolchains");
        query = query.arg(
            "toolchains",
            toolchains
                .into_iter()
                .map(|i| i.into())
                .collect::<Vec<String>>(),
        );
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Remove the provided toolchains from the module source.
    ///
    /// # Arguments
    ///
    /// * `toolchains` - The toolchains to remove.
    pub fn without_toolchains(&self, toolchains: Vec<impl Into<String>>) -> ModuleSource {
        let mut query = self.selection.select("withoutToolchains");
        query = query.arg(
            "toolchains",
            toolchains
                .into_iter()
                .map(|i| i.into())
                .collect::<Vec<String>>(),
        );
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Update the blueprint module to the latest version.
    pub fn with_update_blueprint(&self) -> ModuleSource {
        let query = self.selection.select("withUpdateBlueprint");
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Remove the current blueprint from the module source.
    pub fn without_blueprint(&self) -> ModuleSource {
        let query = self.selection.select("withoutBlueprint");
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Enable the experimental features for the module source.
    ///
    /// # Arguments
    ///
    /// * `features` - The experimental features to enable.
    pub fn with_experimental_features(
        &self,
        features: Vec<ModuleSourceExperimentalFeature>,
    ) -> ModuleSource {
        let mut query = self.selection.select("withExperimentalFeatures");
        query = query.arg("features", features);
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Disable experimental features for the module source.
    ///
    /// # Arguments
    ///
    /// * `features` - The experimental features to disable.
    pub fn without_experimental_features(
        &self,
        features: Vec<ModuleSourceExperimentalFeature>,
    ) -> ModuleSource {
        let mut query = self.selection.select("withoutExperimentalFeatures");
        query = query.arg("features", features);
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The generated files and directories made on top of the module source's context directory.
    pub fn generated_context_directory(&self) -> Directory {
        let query = self.selection.select("generatedContextDirectory");
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The module's dagger.json with any in-memory edits from with* APIs applied, as a diff relative to the source's context directory.
    /// Unlike generatedContextDirectory, this does not run codegen and does not validate the engine version against the running engine, so it can be used to declare an engine requirement newer than the running engine. Loading or serving such a module still fails at moduleSource.asModule.
    pub fn updated_config_directory(&self) -> Directory {
        let query = self.selection.select("updatedConfigDirectory");
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The generated files and directories made on top of the module source's context directory, returned as a Changeset.
    pub fn generated_context_changeset(&self) -> Changeset {
        let query = self.selection.select("generatedContextChangeset");
        Changeset {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return the supplied workspace with this module's generated context applied.
    /// The workspace change baseline is preserved, so a later Workspace.changes call includes this generation together with any other edits made by the caller.
    ///
    /// # Arguments
    ///
    /// * `workspace` - The workspace to apply generated files to.
    pub fn generate(&self, workspace: impl IntoID<Id>) -> Workspace {
        let mut query = self.selection.select("generate");
        query = query.arg_lazy(
            "workspace",
            Box::new(move || {
                let workspace = workspace.clone();
                Box::pin(async move { workspace.into_id().await.unwrap().quote() })
            }),
        );
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// A human readable ref string representation of this module source.
    pub async fn as_string(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("asString");
        query.execute(self.graphql_client.clone()).await
    }
    /// The pinned version of this module source.
    pub async fn pin(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("pin");
        query.execute(self.graphql_client.clone()).await
    }
    /// The full absolute path to the context directory on the caller's host filesystem that this module source is loaded from. Only valid for local module sources.
    pub async fn local_context_directory_path(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("localContextDirectoryPath");
        query.execute(self.graphql_client.clone()).await
    }
    /// Load the source as a module. If this is a local source, the parent directory must have been provided during module source creation
    pub fn as_module(&self) -> Module {
        let query = self.selection.select("asModule");
        Module {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The introspection schema JSON file for this module source.
    /// This file represents the schema visible to the module's source code, including all core types and those from the dependencies.
    /// Note: this is in the context of a module, so some core types may be hidden.
    pub fn introspection_schema_json(&self) -> File {
        let query = self.selection.select("introspectionSchemaJson");
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The client-facing introspection schema JSON file for this module source.
    /// This is the schema consumed by client codegen: unlike introspectionSchemaJson (the module-facing schema), it hides no core types and installs this module (reached via dag.<moduleName>) so a generated client can bind it. The module's dependencies are excluded: a client is generated for a single module plus core, not its dependency graph.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn client_schema_introspection_json(&self) -> File {
        let query = self.selection.select("clientSchemaIntrospectionJson");
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The client-facing introspection schema JSON file for this module source.
    /// This is the schema consumed by client codegen: unlike introspectionSchemaJson (the module-facing schema), it hides no core types and installs this module (reached via dag.<moduleName>) so a generated client can bind it. The module's dependencies are excluded: a client is generated for a single module plus core, not its dependency graph.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn client_schema_introspection_json_opts<'a>(
        &self,
        opts: ModuleSourceClientSchemaIntrospectionJsonOpts<'a>,
    ) -> File {
        let mut query = self.selection.select("clientSchemaIntrospectionJson");
        if let Some(client_version) = opts.client_version {
            query = query.arg("clientVersion", client_version);
        }
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The directory containing the module configuration and source code (source code may be in a subdir).
    ///
    /// # Arguments
    ///
    /// * `path` - A subpath from the source directory to select.
    pub fn directory(&self, path: impl Into<String>) -> Directory {
        let mut query = self.selection.select("directory");
        query = query.arg("path", path.into());
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The ref to clone the root of the git repo from. Only valid for git sources.
    pub async fn clone_ref(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("cloneRef");
        query.execute(self.graphql_client.clone()).await
    }
    /// The URL to the source's git repo in a web browser. Only valid for git sources.
    pub async fn html_url(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("htmlUrl");
        query.execute(self.graphql_client.clone()).await
    }
    /// The URL to access the web view of the repository (e.g., GitHub, GitLab, Bitbucket).
    pub async fn html_repo_url(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("htmlRepoUrl");
        query.execute(self.graphql_client.clone()).await
    }
    /// The specified version of the git repo this source points to.
    pub async fn version(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("version");
        query.execute(self.graphql_client.clone()).await
    }
    /// The resolved commit of the git repo this source points to.
    pub async fn commit(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("commit");
        query.execute(self.graphql_client.clone()).await
    }
    /// The import path corresponding to the root of the git repo this source points to. Only valid for git sources.
    pub async fn repo_root_path(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("repoRootPath");
        query.execute(self.graphql_client.clone()).await
    }
    /// Update the module source with a new client to generate.
    ///
    /// # Arguments
    ///
    /// * `generator` - The generator to use
    /// * `output_dir` - The output directory for the generated client.
    pub fn with_client(
        &self,
        generator: impl Into<String>,
        output_dir: impl Into<String>,
    ) -> ModuleSource {
        let mut query = self.selection.select("withClient");
        query = query.arg("generator", generator.into());
        query = query.arg("outputDir", output_dir.into());
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Update one or more clients.
    ///
    /// # Arguments
    ///
    /// * `clients` - The clients to update
    pub fn with_updated_clients(&self, clients: Vec<impl Into<String>>) -> ModuleSource {
        let mut query = self.selection.select("withUpdatedClients");
        query = query.arg(
            "clients",
            clients
                .into_iter()
                .map(|i| i.into())
                .collect::<Vec<String>>(),
        );
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Remove a client from the module source.
    ///
    /// # Arguments
    ///
    /// * `path` - The path of the client to remove.
    pub fn without_client(&self, path: impl Into<String>) -> ModuleSource {
        let mut query = self.selection.select("withoutClient");
        query = query.arg("path", path.into());
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Whether an existing module config file was found.
    pub async fn config_exists(&self) -> Result<bool, DaggerError> {
        let query = self.selection.select("configExists");
        query.execute(self.graphql_client.clone()).await
    }
    /// The name of the module, including any setting via the withName API.
    pub async fn module_name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("moduleName");
        query.execute(self.graphql_client.clone()).await
    }
    /// The original name of the module as read from the module config file (or set for the first time with the withName API).
    pub async fn module_original_name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("moduleOriginalName");
        query.execute(self.graphql_client.clone()).await
    }
    /// The engine version of the module.
    pub async fn engine_version(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("engineVersion");
        query.execute(self.graphql_client.clone()).await
    }
    /// The SDK configuration of the module.
    pub async fn sdk(&self) -> Result<Option<SdkConfig>, DaggerError> {
        let query = self.selection.select("sdk");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| SdkConfig {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("SDKConfig"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// The dependencies of the module source.
    pub async fn dependencies(&self) -> Result<Vec<ModuleSource>, DaggerError> {
        let query = self.selection.select("dependencies");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| ModuleSource {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("ModuleSource"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// The blueprint referenced by the module source.
    pub fn blueprint(&self) -> ModuleSource {
        let query = self.selection.select("blueprint");
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The toolchains referenced by the module source.
    pub async fn toolchains(&self) -> Result<Vec<ModuleSource>, DaggerError> {
        let query = self.selection.select("toolchains");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| ModuleSource {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("ModuleSource"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// The clients generated for the module.
    pub async fn config_clients(&self) -> Result<Vec<ModuleConfigClient>, DaggerError> {
        let query = self.selection.select("configClients");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| ModuleConfigClient {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("ModuleConfigClient"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// The path, relative to the context directory, that contains the module config.
    pub async fn source_root_subpath(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("sourceRootSubpath");
        query.execute(self.graphql_client.clone()).await
    }
    /// The full directory loaded for the module source, including the source code as a subdirectory.
    pub fn context_directory(&self) -> Directory {
        let query = self.selection.select("contextDirectory");
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The kind of module source (currently local, git or dir).
    pub async fn kind(&self) -> Result<ModuleSourceKind, DaggerError> {
        let query = self.selection.select("kind");
        query.execute(self.graphql_client.clone()).await
    }
    /// The names the engine gives this module's own declarations, by the naming rules of the version the module is named by: its engine version, capped at the engine's own.
    /// Modules declaring a version before the identifier casing cut get the legacy strcase names; later ones get the engine's identifier naming rules.
    /// For SDK codegen, which must reproduce these names before the module is loaded: this reads only the source's name, original name and engine version, so it answers before the module's entrypoint is generated.
    /// It answers for the module under its own name (moduleName). A workspace or toolchain that loads the module under another name namespaces its types under that name instead, which this doesn't reflect.
    pub fn naming(&self) -> ModuleNaming {
        let query = self.selection.select("naming");
        ModuleNaming {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for ModuleSource {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
impl Syncer for ModuleSource {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
    fn sync(&self) -> impl core::future::Future<Output = Result<Self, DaggerError>> + Send {
        let query = self.selection.select("sync");
        let proc = self.proc.clone();
        let graphql_client = self.graphql_client.clone();
        async move {
            let id: Id = query.execute(graphql_client.clone()).await?;
            Ok(Self {
                proc,
                selection: query
                    .root()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("ModuleSource"),
                graphql_client,
            })
        }
    }
}
#[derive(Clone)]
pub struct Naming {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct NamingFormatIdentifiersOpts {
    /// How to write acronyms and terms where a word starts with a capital.
    #[builder(setter(into, strip_option), default)]
    pub acronyms: Option<AcronymStyle>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct NamingModuleOpts<'a> {
    /// The module's original name, when it's loaded under another (as a dependency alias): its main object and namespaced type names are spelled after it. Defaults to name.
    #[builder(setter(into, strip_option), default)]
    pub original_name: Option<&'a str>,
}
impl IntoID<Id> for Naming {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Naming {
    fn graphql_type() -> &'static str {
        "Naming"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Naming {
    /// A unique identifier for this Naming.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The normalized engine version these rules answer for.
    pub async fn version(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("version");
        query.execute(self.graphql_client.clone()).await
    }
    /// Parse a name in any casing into words.
    /// Known acronyms and terms come from the naming dictionary; everything else falls back to the case heuristic. Errors on non-ASCII input, input with no letters or digits, or input over 256 bytes.
    ///
    /// # Arguments
    ///
    /// * `name` - The name to parse.
    pub fn identifier(&self, name: impl Into<String>) -> Identifier {
        let mut query = self.selection.select("identifier");
        query = query.arg("name", name.into());
        Identifier {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Format many names at once, for codegen. Returns them in input order.
    ///
    /// # Arguments
    ///
    /// * `names` - The names to format, in any casing.
    /// * `casing` - The casing to format the names in.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn format_identifiers(
        &self,
        names: Vec<impl Into<String>>,
        casing: Casing,
    ) -> Result<Vec<String>, DaggerError> {
        let mut query = self.selection.select("formatIdentifiers");
        query = query.arg(
            "names",
            names.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        query = query.arg("casing", casing);
        query.execute(self.graphql_client.clone()).await
    }
    /// Format many names at once, for codegen. Returns them in input order.
    ///
    /// # Arguments
    ///
    /// * `names` - The names to format, in any casing.
    /// * `casing` - The casing to format the names in.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn format_identifiers_opts(
        &self,
        names: Vec<impl Into<String>>,
        casing: Casing,
        opts: NamingFormatIdentifiersOpts,
    ) -> Result<Vec<String>, DaggerError> {
        let mut query = self.selection.select("formatIdentifiers");
        query = query.arg(
            "names",
            names.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        query = query.arg("casing", casing);
        if let Some(acronyms) = opts.acronyms {
            query = query.arg("acronyms", acronyms);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// The acronyms and terms used to parse and format identifiers.
    pub async fn dictionary(&self) -> Result<Vec<NamingTerm>, DaggerError> {
        let query = self.selection.select("dictionary");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| NamingTerm {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("NamingTerm"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// The names the engine gives the declarations of a module named by these rules.
    ///
    /// # Arguments
    ///
    /// * `name` - The module's name, which namespaces its types.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn module(&self, name: impl Into<String>) -> ModuleNaming {
        let mut query = self.selection.select("module");
        query = query.arg("name", name.into());
        ModuleNaming {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The names the engine gives the declarations of a module named by these rules.
    ///
    /// # Arguments
    ///
    /// * `name` - The module's name, which namespaces its types.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn module_opts<'a>(
        &self,
        name: impl Into<String>,
        opts: NamingModuleOpts<'a>,
    ) -> ModuleNaming {
        let mut query = self.selection.select("module");
        query = query.arg("name", name.into());
        if let Some(original_name) = opts.original_name {
            query = query.arg("originalName", original_name);
        }
        ModuleNaming {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for Naming {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct NamingTerm {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for NamingTerm {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for NamingTerm {
    fn graphql_type() -> &'static str {
        "NamingTerm"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl NamingTerm {
    /// A unique identifier for this NamingTerm.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Standard spelling: "HTTP", "IPv6", "GitHub", "iOS".
    pub async fn spelling(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("spelling");
        query.execute(self.graphql_client.clone()).await
    }
    /// Spelling in the CAPITALIZED style: "Http", "Ipv6", "GitHub", "Ios".
    pub async fn capitalized(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("capitalized");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for NamingTerm {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct ObjectTypeDef {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for ObjectTypeDef {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for ObjectTypeDef {
    fn graphql_type() -> &'static str {
        "ObjectTypeDef"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl ObjectTypeDef {
    /// A unique identifier for this ObjectTypeDef.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The name of the object.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// The doc string for the object, if any.
    pub async fn description(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("description");
        query.execute(self.graphql_client.clone()).await
    }
    /// The location of this object declaration.
    pub async fn source_map(&self) -> Result<Option<SourceMap>, DaggerError> {
        let query = self.selection.select("sourceMap");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| SourceMap {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("SourceMap"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// The reason this enum member is deprecated, if any.
    pub async fn deprecated(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("deprecated");
        query.execute(self.graphql_client.clone()).await
    }
    /// If this ObjectTypeDef is associated with a Module, the name of the module. Unset otherwise.
    pub async fn source_module_name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("sourceModuleName");
        query.execute(self.graphql_client.clone()).await
    }
    /// Static fields defined on this object, if any.
    pub async fn fields(&self) -> Result<Vec<FieldTypeDef>, DaggerError> {
        let query = self.selection.select("fields");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| FieldTypeDef {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("FieldTypeDef"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Functions defined on this object, if any.
    pub async fn functions(&self) -> Result<Vec<Function>, DaggerError> {
        let query = self.selection.select("functions");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| Function {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("Function"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// The function used to construct new instances of this object, if any.
    pub async fn constructor(&self) -> Result<Option<Function>, DaggerError> {
        let query = self.selection.select("constructor");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| Function {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Function"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
}
impl Node for ObjectTypeDef {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Port {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for Port {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Port {
    fn graphql_type() -> &'static str {
        "Port"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Port {
    /// A unique identifier for this Port.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The port number.
    pub async fn port(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("port");
        query.execute(self.graphql_client.clone()).await
    }
    /// The transport layer protocol.
    pub async fn protocol(&self) -> Result<NetworkProtocol, DaggerError> {
        let query = self.selection.select("protocol");
        query.execute(self.graphql_client.clone()).await
    }
    /// The port description.
    pub async fn description(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("description");
        query.execute(self.graphql_client.clone()).await
    }
    /// Skip the health check when run as a service.
    pub async fn experimental_skip_healthcheck(&self) -> Result<bool, DaggerError> {
        let query = self.selection.select("experimentalSkipHealthcheck");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for Port {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Prompt {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct PromptBooleanOpts {
    /// The answer selected to begin with, and the answer when nobody can be asked (the client is not interactive).
    #[builder(setter(into, strip_option), default)]
    pub default: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct PromptStringOpts<'a> {
    /// The text the answer starts with, and the answer when nobody can be asked (the client is not interactive).
    #[builder(setter(into, strip_option), default)]
    pub default: Option<&'a str>,
    /// Accept several lines.
    #[builder(setter(into, strip_option), default)]
    pub multiline: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct PromptSecretOpts {
    /// Accept several lines.
    #[builder(setter(into, strip_option), default)]
    pub multiline: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct PromptWithChoiceOpts<'a> {
    /// What choosing it means, shown beneath the label.
    #[builder(setter(into, strip_option), default)]
    pub description: Option<&'a str>,
    /// Recommend this choice, which is marked so and selected to begin with. At most one choice is recommended.
    /// It is the answer when nobody can be asked (the client is not interactive).
    #[builder(setter(into, strip_option), default)]
    pub recommended: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct PromptChoiceOpts {
    /// Let the user attach notes to their answer.
    #[builder(setter(into, strip_option), default)]
    pub allow_notes: Option<bool>,
    /// Let the user answer in their own words instead of making a choice.
    #[builder(setter(into, strip_option), default)]
    pub allow_other: Option<bool>,
}
impl IntoID<Id> for Prompt {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Prompt {
    fn graphql_type() -> &'static str {
        "Prompt"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Prompt {
    /// A unique identifier for this Prompt.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Ask for a yes or no answer.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn boolean(&self) -> Result<bool, DaggerError> {
        let query = self.selection.select("boolean");
        query.execute(self.graphql_client.clone()).await
    }
    /// Ask for a yes or no answer.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn boolean_opts(&self, opts: PromptBooleanOpts) -> Result<bool, DaggerError> {
        let mut query = self.selection.select("boolean");
        if let Some(default) = opts.default {
            query = query.arg("default", default);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// Ask for a text answer.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn string(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("string");
        query.execute(self.graphql_client.clone()).await
    }
    /// Ask for a text answer.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn string_opts<'a>(&self, opts: PromptStringOpts<'a>) -> Result<String, DaggerError> {
        let mut query = self.selection.select("string");
        if let Some(default) = opts.default {
            query = query.arg("default", default);
        }
        if let Some(multiline) = opts.multiline {
            query = query.arg("multiline", multiline);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// Ask for a secret value, masking the user's input.
    /// The answer is never remembered beyond the session. When nobody can be asked (the client is not interactive), this is an error.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn secret(&self) -> Secret {
        let query = self.selection.select("secret");
        Secret {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Ask for a secret value, masking the user's input.
    /// The answer is never remembered beyond the session. When nobody can be asked (the client is not interactive), this is an error.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn secret_opts(&self, opts: PromptSecretOpts) -> Secret {
        let mut query = self.selection.select("secret");
        if let Some(multiline) = opts.multiline {
            query = query.arg("multiline", multiline);
        }
        Secret {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Offer one more choice to answer with, after those already offered.
    /// The choices are only asked for by choice: the other kinds of answer take none.
    ///
    /// # Arguments
    ///
    /// * `id` - What identifies the choice in the answer; unique among the choices.
    /// * `label` - The choice, as shown to the user.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_choice(&self, id: impl Into<String>, label: impl Into<String>) -> Prompt {
        let mut query = self.selection.select("withChoice");
        query = query.arg("id", id.into());
        query = query.arg("label", label.into());
        Prompt {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Offer one more choice to answer with, after those already offered.
    /// The choices are only asked for by choice: the other kinds of answer take none.
    ///
    /// # Arguments
    ///
    /// * `id` - What identifies the choice in the answer; unique among the choices.
    /// * `label` - The choice, as shown to the user.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_choice_opts<'a>(
        &self,
        id: impl Into<String>,
        label: impl Into<String>,
        opts: PromptWithChoiceOpts<'a>,
    ) -> Prompt {
        let mut query = self.selection.select("withChoice");
        query = query.arg("id", id.into());
        query = query.arg("label", label.into());
        if let Some(description) = opts.description {
            query = query.arg("description", description);
        }
        if let Some(recommended) = opts.recommended {
            query = query.arg("recommended", recommended);
        }
        Prompt {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Ask for one of the choices offered with withChoice; at least two are needed.
    /// The answers are remembered per set of choices: another set of choices is another question.
    /// When nobody can be asked (the client is not interactive), the recommended choice is the answer; without one, this is an error.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn choice(&self) -> PromptAnswer {
        let query = self.selection.select("choice");
        PromptAnswer {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Ask for one of the choices offered with withChoice; at least two are needed.
    /// The answers are remembered per set of choices: another set of choices is another question.
    /// When nobody can be asked (the client is not interactive), the recommended choice is the answer; without one, this is an error.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn choice_opts(&self, opts: PromptChoiceOpts) -> PromptAnswer {
        let mut query = self.selection.select("choice");
        if let Some(allow_other) = opts.allow_other {
            query = query.arg("allowOther", allow_other);
        }
        if let Some(allow_notes) = opts.allow_notes {
            query = query.arg("allowNotes", allow_notes);
        }
        PromptAnswer {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for Prompt {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct PromptAnswer {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for PromptAnswer {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for PromptAnswer {
    fn graphql_type() -> &'static str {
        "PromptAnswer"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl PromptAnswer {
    /// A unique identifier for this PromptAnswer.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The ID of the choice made, or an empty string when the user answered in their own words (other).
    pub async fn choice(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("choice");
        query.execute(self.graphql_client.clone()).await
    }
    /// The user's answer in their own words, instead of a choice; an empty string when they made one.
    pub async fn other(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("other");
        query.execute(self.graphql_client.clone()).await
    }
    /// Notes the user attached to their answer; may be empty.
    pub async fn notes(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("notes");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for PromptAnswer {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Query {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct QueryMacOpts<'a> {
    /// Required VM CPU architecture, for example arm64. Leave empty to accept any available architecture.
    #[builder(setter(into, strip_option), default)]
    pub arch: Option<&'a str>,
    /// Run each command in a private VM. This does not grant administrator privileges or retain VM changes between commands.
    #[builder(setter(into, strip_option), default)]
    pub exclusive: Option<bool>,
    /// Required macOS version. Leave empty to accept any available version. The built-in image provider accepts 15 or 15.3.1. Other providers match the configured version exactly.
    #[builder(setter(into, strip_option), default)]
    pub mac_os_version: Option<&'a str>,
    /// Use this trusted VM provider instead of the client default. It receives the workspace, commands, and any secrets and nested session access you give them.
    #[builder(setter(into, strip_option), default)]
    pub provider: Option<Id>,
    /// Exact Xcode release, such as 16.4. The managed VM installs it on first use. On the VM host, save the requested archive in ~/Downloads. Dagger opens Apple Developer in your browser if the archive is missing. Omit to skip Xcode setup.
    #[builder(setter(into, strip_option), default)]
    pub xcode_version: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct QueryFileOpts {
    /// Permissions of the new file. Example: 0600
    #[builder(setter(into, strip_option), default)]
    pub permissions: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct QueryBlobOpts {
    /// Permissions of the new file. Example: 0600
    #[builder(setter(into, strip_option), default)]
    pub permissions: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct QueryGitOpts<'a> {
    /// A service which must be started before the repo is fetched.
    #[builder(setter(into, strip_option), default)]
    pub experimental_service_host: Option<Id>,
    /// Secret used to populate the Authorization HTTP header
    #[builder(setter(into, strip_option), default)]
    pub http_auth_header: Option<Id>,
    /// Ask this provider for HTTP credentials for this remote. Cannot be combined with other authentication options.
    #[builder(setter(into, strip_option), default)]
    pub http_auth_provider: Option<Id>,
    /// Secret used to populate the password during basic HTTP Authorization
    #[builder(setter(into, strip_option), default)]
    pub http_auth_token: Option<Id>,
    /// Username used to populate the password during basic HTTP Authorization
    #[builder(setter(into, strip_option), default)]
    pub http_auth_username: Option<&'a str>,
    /// DEPRECATED: Set to true to keep .git directory.
    #[builder(setter(into, strip_option), default)]
    pub keep_git_dir: Option<bool>,
    /// Set SSH auth socket
    #[builder(setter(into, strip_option), default)]
    pub ssh_auth_socket: Option<Id>,
    /// Set SSH known hosts
    #[builder(setter(into, strip_option), default)]
    pub ssh_known_hosts: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct QueryContainerOpts {
    /// Platform to initialize the container with. Defaults to the native platform of the current engine
    #[builder(setter(into, strip_option), default)]
    pub platform: Option<Platform>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct QueryCacheVolumeOpts<'a> {
    /// Whether a file of one copy of this volume may be added to a copy that lacks it.
    /// When Dagger Cloud starts a check on a new engine, it fills the volume from the copies that earlier runs saved. If this is true and several copies are available, as when a check was split over several engines, the volume gets the files of all of them. A file that several copies have stays as the first copy has it.
    /// Set it for volumes whose files stand alone: downloads, and caches that store each entry under a hash.
    /// Do not set it for volumes whose files have to match each other, such as the incremental build state of tsc.
    /// It is part of the volume's identity, as sharing and owner are: the volume with this set and the volume with the same key without it are two volumes. Adding it to a volume that has been used starts a new, empty volume.
    #[builder(setter(into, strip_option), default)]
    pub mergeable: Option<bool>,
    /// A user:group to set for the cache volume root.
    /// The user and group can either be an ID (1000:1000) or a name (foo:bar).
    /// If the group is omitted, it defaults to the same as the user.
    #[builder(setter(into, strip_option), default)]
    pub owner: Option<&'a str>,
    /// Sharing mode of the cache volume.
    #[builder(setter(into, strip_option), default)]
    pub sharing: Option<CacheSharingMode>,
    /// Identifier of the directory to use as the cache volume's root.
    #[builder(setter(into, strip_option), default)]
    pub source: Option<Id>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct QueryEngineVolumeOpts<'a> {
    /// Optional existing subdirectory within the volume payload to mount.
    #[builder(setter(into, strip_option), default)]
    pub subdir: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct QuerySshfsVolumeOpts<'a> {
    /// Optional cache equivalence key. If set, volumes with the same cacheKey may be considered equivalent for cache lookups, still subject to their resource dependencies.
    #[builder(setter(into, strip_option), default)]
    pub cache_key: Option<&'a str>,
    /// Service to use as the SSHFS network endpoint while verifying the original host key.
    #[builder(setter(into, strip_option), default)]
    pub experimental_service_host: Option<Id>,
    /// Resolve symlinks on the remote host, so they appear as the files and directories they point to. Without it, absolute symlinks and symlinks containing ".." can't be read. With it, creating a symlink in the volume fails.
    #[builder(setter(into, strip_option), default)]
    pub follow_symlinks: Option<bool>,
    /// Disable SSH host key verification. This is insecure and must be explicitly opted into.
    #[builder(setter(into, strip_option), default)]
    pub insecure_skip_host_key_check: Option<bool>,
    /// known_hosts material used to verify the remote host key. Required unless insecureSkipHostKeyCheck is true.
    #[builder(setter(into, strip_option), default)]
    pub known_hosts: Option<Id>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct QuerySecretOpts<'a> {
    /// If set, the given string will be used as the cache key for this secret. This means that any secrets with the same cache key will be considered equivalent in terms of cache lookups, even if they have different URIs or plaintext values.
    /// For example, two secrets with the same cache key provided as secret env vars to other wise equivalent containers will result in the container withExecs hitting the cache for each other.
    /// If not set, the cache key for the secret will be derived from its plaintext value as looked up when the secret is constructed.
    #[builder(setter(into, strip_option), default)]
    pub cache_key: Option<&'a str>,
    /// Resolve this URI with the specified provider. The provider receives the full URI. A failed lookup stops the call.
    #[builder(setter(into, strip_option), default)]
    pub provider: Option<Id>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct QueryPromptOpts<'a> {
    /// Remember answers beyond the session under this key, in the user's configuration (prompt-answers.json in Dagger's configuration directory, where they can be removed), for the asking module only. The user is told so when asked.
    /// Only modules loaded from git are remembered so; secrets never are.
    #[builder(setter(into, strip_option), default)]
    pub key: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct QueryHttpOpts<'a> {
    /// Secret used to populate the Authorization HTTP header
    #[builder(setter(into, strip_option), default)]
    pub auth_header: Option<Id>,
    /// Expected digest of the downloaded content (e.g., "sha256:...").
    #[builder(setter(into, strip_option), default)]
    pub checksum: Option<&'a str>,
    /// A service which must be started before the URL is fetched.
    #[builder(setter(into, strip_option), default)]
    pub experimental_service_host: Option<Id>,
    /// File name to use for the file. Defaults to the last part of the URL.
    #[builder(setter(into, strip_option), default)]
    pub name: Option<&'a str>,
    /// Permissions to set on the file.
    #[builder(setter(into, strip_option), default)]
    pub permissions: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct QueryModuleSourceOpts<'a> {
    /// If true, do not error out if the provided ref string is a local path and does not exist yet. Useful when initializing new modules in directories that don't exist yet.
    #[builder(setter(into, strip_option), default)]
    pub allow_not_exists: Option<bool>,
    /// If true, do not attempt to find a module config file in a parent directory of the provided path. Only relevant for local module sources.
    #[builder(setter(into, strip_option), default)]
    pub disable_find_up: Option<bool>,
    /// The pinned version of the module source
    #[builder(setter(into, strip_option), default)]
    pub ref_pin: Option<&'a str>,
    /// If set, error out if the ref string is not of the provided requireKind.
    #[builder(setter(into, strip_option), default)]
    pub require_kind: Option<ModuleSourceKind>,
    /// Version query for a Git module source.
    #[builder(setter(into, strip_option), default)]
    pub version: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct QueryCurrentTypeDefsOpts {
    /// Strip core API functions from the Query type, leaving only module-sourced functions (constructors, workspace main proxies, etc.).
    /// Core types (Container, Directory, etc.) are kept so return types and method chaining still work.
    #[builder(setter(into, strip_option), default)]
    pub hide_core: Option<bool>,
    /// Return the full referenced typedef closure instead of only top-level served typedefs.
    #[builder(setter(into, strip_option), default)]
    pub return_all_types: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct QueryServeModuleOpts<'a> {
    /// The pinned version of a remote module address.
    #[builder(setter(into, strip_option), default)]
    pub ref_pin: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct QueryLlmOpts<'a> {
    /// The model to converse with, e.g. "claude-sonnet-4-5" or "gpt-5.4". Defaults to the configured default model.
    #[builder(setter(into, strip_option), default)]
    pub model: Option<&'a str>,
    /// The provider serving the model, e.g. "openai". Overrides the provider otherwise inferred from the model name — useful when the name matches no known pattern (e.g. a fine-tune), or matches the wrong one.
    #[builder(setter(into, strip_option), default)]
    pub provider: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct QueryNamingOpts<'a> {
    /// The engine version to answer for, e.g. the engine version a module declares. Defaults to the caller's. Normalized as a module's is: a version past the engine's is capped at the engine's own.
    #[builder(setter(into, strip_option), default)]
    pub version: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct QueryEnvFileOpts {
    /// Replace "${VAR}" or "$VAR" with the value of other vars
    #[builder(setter(into, strip_option), default)]
    pub expand: Option<bool>,
}
impl IntoID<Id> for Query {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Query {
    fn graphql_type() -> &'static str {
        "Query"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Query {
    /// A unique identifier for this Query.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Load any object by its ID.
    pub async fn node(&self, id: impl IntoID<Id>) -> Result<Option<NodeClient>, DaggerError> {
        let mut query = self.selection.select("node");
        query = query.arg_lazy(
            "id",
            Box::new(move || {
                let id = id.clone();
                Box::pin(async move { id.into_id().await.unwrap().quote() })
            }),
        );
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| NodeClient {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Node"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// Get the current Dagger Engine version.
    pub async fn version(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("version");
        query.execute(self.graphql_client.clone()).await
    }
    /// The current UTC time in RFC3339 format. Never cached.
    pub async fn current_timestamp(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("currentTimestamp");
        query.execute(self.graphql_client.clone()).await
    }
    /// Name the current session.
    /// The title renames the session wherever its telemetry is shown (the calling client's primary span, e.g. the CLI's command span) and labels its engine archive, as listed by dagger agent --resume. The latest title wins. Only the session's main client may set it.
    ///
    /// # Arguments
    ///
    /// * `title` - The title, sanitized to a single printable line.
    pub async fn set_session_title(&self, title: impl Into<String>) -> Result<Void, DaggerError> {
        let mut query = self.selection.select("setSessionTitle");
        query = query.arg("title", title.into());
        query.execute(self.graphql_client.clone()).await
    }
    /// Creates an empty directory.
    pub fn directory(&self) -> Directory {
        let query = self.selection.select("directory");
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Creates an empty changeset
    pub fn changeset(&self) -> Changeset {
        let query = self.selection.select("changeset");
        Changeset {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Use a server on this socket to supply macOS VMs on demand.
    ///
    /// # Arguments
    ///
    /// * `socket` - A socket serving dagger.mac.Machines and dagger.mac.Interactive.
    pub fn mac_provider(&self, socket: impl IntoID<Id>) -> MacProvider {
        let mut query = self.selection.select("macProvider");
        query = query.arg_lazy(
            "socket",
            Box::new(move || {
                let socket = socket.clone();
                Box::pin(async move { socket.into_id().await.unwrap().quote() })
            }),
        );
        MacProvider {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Create an empty native macOS workspace. Dagger acquires a matching VM when an operation needs it.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn mac(&self) -> MacContainer {
        let query = self.selection.select("mac");
        MacContainer {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Create an empty native macOS workspace. Dagger acquires a matching VM when an operation needs it.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn mac_opts<'a>(&self, opts: QueryMacOpts<'a>) -> MacContainer {
        let mut query = self.selection.select("mac");
        if let Some(arch) = opts.arch {
            query = query.arg("arch", arch);
        }
        if let Some(mac_os_version) = opts.mac_os_version {
            query = query.arg("macOSVersion", mac_os_version);
        }
        if let Some(xcode_version) = opts.xcode_version {
            query = query.arg("xcodeVersion", xcode_version);
        }
        if let Some(provider) = opts.provider {
            query = query.arg("provider", provider);
        }
        if let Some(exclusive) = opts.exclusive {
            query = query.arg("exclusive", exclusive);
        }
        MacContainer {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Creates a file with the specified contents.
    ///
    /// # Arguments
    ///
    /// * `name` - Name of the new file. Example: "foo.txt"
    /// * `contents` - Contents of the new file. Example: "Hello world!"
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn file(&self, name: impl Into<String>, contents: impl Into<String>) -> File {
        let mut query = self.selection.select("file");
        query = query.arg("name", name.into());
        query = query.arg("contents", contents.into());
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Creates a file with the specified contents.
    ///
    /// # Arguments
    ///
    /// * `name` - Name of the new file. Example: "foo.txt"
    /// * `contents` - Contents of the new file. Example: "Hello world!"
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn file_opts(
        &self,
        name: impl Into<String>,
        contents: impl Into<String>,
        opts: QueryFileOpts,
    ) -> File {
        let mut query = self.selection.select("file");
        query = query.arg("name", name.into());
        query = query.arg("contents", contents.into());
        if let Some(permissions) = opts.permissions {
            query = query.arg("permissions", permissions);
        }
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Creates a file from arbitrary binary contents.
    ///
    /// # Arguments
    ///
    /// * `name` - Name of the new file. Example: "archive.tar"
    /// * `contents` - Binary contents of the new file, encoded as base64 at the GraphQL boundary.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn blob(&self, name: impl Into<String>, contents: Bytes) -> File {
        let mut query = self.selection.select("blob");
        query = query.arg("name", name.into());
        query = query.arg("contents", contents);
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Creates a file from arbitrary binary contents.
    ///
    /// # Arguments
    ///
    /// * `name` - Name of the new file. Example: "archive.tar"
    /// * `contents` - Binary contents of the new file, encoded as base64 at the GraphQL boundary.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn blob_opts(&self, name: impl Into<String>, contents: Bytes, opts: QueryBlobOpts) -> File {
        let mut query = self.selection.select("blob");
        query = query.arg("name", name.into());
        query = query.arg("contents", contents);
        if let Some(permissions) = opts.permissions {
            query = query.arg("permissions", permissions);
        }
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Use a server on this socket to obtain Git HTTP credentials on demand.
    ///
    /// # Arguments
    ///
    /// * `socket` - A socket serving dagger.git.v1.GitHTTPAuth.
    pub fn git_http_auth_provider(&self, socket: impl IntoID<Id>) -> GitHttpAuthProvider {
        let mut query = self.selection.select("gitHttpAuthProvider");
        query = query.arg_lazy(
            "socket",
            Box::new(move || {
                let socket = socket.clone();
                Box::pin(async move { socket.into_id().await.unwrap().quote() })
            }),
        );
        GitHttpAuthProvider {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Queries a Git repository.
    ///
    /// # Arguments
    ///
    /// * `url` - URL of the git repository.
    ///
    /// Can be formatted as `https://{host}/{owner}/{repo}`, `git@{host}:{owner}/{repo}`.
    ///
    /// Suffix ".git" is optional.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn git(&self, url: impl Into<String>) -> GitRepository {
        let mut query = self.selection.select("git");
        query = query.arg("url", url.into());
        GitRepository {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Queries a Git repository.
    ///
    /// # Arguments
    ///
    /// * `url` - URL of the git repository.
    ///
    /// Can be formatted as `https://{host}/{owner}/{repo}`, `git@{host}:{owner}/{repo}`.
    ///
    /// Suffix ".git" is optional.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn git_opts<'a>(&self, url: impl Into<String>, opts: QueryGitOpts<'a>) -> GitRepository {
        let mut query = self.selection.select("git");
        query = query.arg("url", url.into());
        if let Some(keep_git_dir) = opts.keep_git_dir {
            query = query.arg("keepGitDir", keep_git_dir);
        }
        if let Some(ssh_known_hosts) = opts.ssh_known_hosts {
            query = query.arg("sshKnownHosts", ssh_known_hosts);
        }
        if let Some(ssh_auth_socket) = opts.ssh_auth_socket {
            query = query.arg("sshAuthSocket", ssh_auth_socket);
        }
        if let Some(http_auth_username) = opts.http_auth_username {
            query = query.arg("httpAuthUsername", http_auth_username);
        }
        if let Some(http_auth_token) = opts.http_auth_token {
            query = query.arg("httpAuthToken", http_auth_token);
        }
        if let Some(http_auth_header) = opts.http_auth_header {
            query = query.arg("httpAuthHeader", http_auth_header);
        }
        if let Some(experimental_service_host) = opts.experimental_service_host {
            query = query.arg("experimentalServiceHost", experimental_service_host);
        }
        if let Some(http_auth_provider) = opts.http_auth_provider {
            query = query.arg("httpAuthProvider", http_auth_provider);
        }
        GitRepository {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Use a server on this socket to obtain container registry credentials on demand.
    ///
    /// # Arguments
    ///
    /// * `socket` - A socket serving dagger.registry.v1.ContainerRegistryAuth.
    pub fn container_registry_auth_provider(
        &self,
        socket: impl IntoID<Id>,
    ) -> ContainerRegistryAuthProvider {
        let mut query = self.selection.select("containerRegistryAuthProvider");
        query = query.arg_lazy(
            "socket",
            Box::new(move || {
                let socket = socket.clone();
                Box::pin(async move { socket.into_id().await.unwrap().quote() })
            }),
        );
        ContainerRegistryAuthProvider {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Creates a scratch container, with no image or metadata.
    /// To pull an image, follow up with the "from" function.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn container(&self) -> Container {
        let query = self.selection.select("container");
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Creates a scratch container, with no image or metadata.
    /// To pull an image, follow up with the "from" function.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn container_opts(&self, opts: QueryContainerOpts) -> Container {
        let mut query = self.selection.select("container");
        if let Some(platform) = opts.platform {
            query = query.arg("platform", platform);
        }
        Container {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Constructs a cache volume for a given cache key.
    ///
    /// # Arguments
    ///
    /// * `key` - A string identifier to target this cache volume (e.g., "modules-cache").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn cache_volume(&self, key: impl Into<String>) -> CacheVolume {
        let mut query = self.selection.select("cacheVolume");
        query = query.arg("key", key.into());
        CacheVolume {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Constructs a cache volume for a given cache key.
    ///
    /// # Arguments
    ///
    /// * `key` - A string identifier to target this cache volume (e.g., "modules-cache").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn cache_volume_opts<'a>(
        &self,
        key: impl Into<String>,
        opts: QueryCacheVolumeOpts<'a>,
    ) -> CacheVolume {
        let mut query = self.selection.select("cacheVolume");
        query = query.arg("key", key.into());
        if let Some(source) = opts.source {
            query = query.arg("source", source);
        }
        if let Some(sharing) = opts.sharing {
            query = query.arg("sharing", sharing);
        }
        if let Some(owner) = opts.owner {
            query = query.arg("owner", owner);
        }
        if let Some(mergeable) = opts.mergeable {
            query = query.arg("mergeable", mergeable);
        }
        CacheVolume {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Constructs an engine-managed volume backed by operator-provided storage beneath the configured engine state root.
    ///
    /// # Arguments
    ///
    /// * `name` - Canonical slash-separated volume name beneath the engine volume namespace.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn engine_volume(&self, name: impl Into<String>) -> Volume {
        let mut query = self.selection.select("engineVolume");
        query = query.arg("name", name.into());
        Volume {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Constructs an engine-managed volume backed by operator-provided storage beneath the configured engine state root.
    ///
    /// # Arguments
    ///
    /// * `name` - Canonical slash-separated volume name beneath the engine volume namespace.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn engine_volume_opts<'a>(
        &self,
        name: impl Into<String>,
        opts: QueryEngineVolumeOpts<'a>,
    ) -> Volume {
        let mut query = self.selection.select("engineVolume");
        query = query.arg("name", name.into());
        if let Some(subdir) = opts.subdir {
            query = query.arg("subdir", subdir);
        }
        Volume {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Constructs an SSHFS volume.
    ///
    /// # Arguments
    ///
    /// * `endpoint` - SSHFS endpoint URL in the form sshfs://user@host[:port]/absolute/path.
    /// * `private_key` - Private key secret used to authenticate to the remote host.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn sshfs_volume(
        &self,
        endpoint: impl Into<String>,
        private_key: impl IntoID<Id>,
    ) -> Volume {
        let mut query = self.selection.select("sshfsVolume");
        query = query.arg("endpoint", endpoint.into());
        query = query.arg_lazy(
            "privateKey",
            Box::new(move || {
                let private_key = private_key.clone();
                Box::pin(async move { private_key.into_id().await.unwrap().quote() })
            }),
        );
        Volume {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Constructs an SSHFS volume.
    ///
    /// # Arguments
    ///
    /// * `endpoint` - SSHFS endpoint URL in the form sshfs://user@host[:port]/absolute/path.
    /// * `private_key` - Private key secret used to authenticate to the remote host.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn sshfs_volume_opts<'a>(
        &self,
        endpoint: impl Into<String>,
        private_key: impl IntoID<Id>,
        opts: QuerySshfsVolumeOpts<'a>,
    ) -> Volume {
        let mut query = self.selection.select("sshfsVolume");
        query = query.arg("endpoint", endpoint.into());
        query = query.arg_lazy(
            "privateKey",
            Box::new(move || {
                let private_key = private_key.clone();
                Box::pin(async move { private_key.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(known_hosts) = opts.known_hosts {
            query = query.arg("knownHosts", known_hosts);
        }
        if let Some(cache_key) = opts.cache_key {
            query = query.arg("cacheKey", cache_key);
        }
        if let Some(insecure_skip_host_key_check) = opts.insecure_skip_host_key_check {
            query = query.arg("insecureSkipHostKeyCheck", insecure_skip_host_key_check);
        }
        if let Some(experimental_service_host) = opts.experimental_service_host {
            query = query.arg("experimentalServiceHost", experimental_service_host);
        }
        if let Some(follow_symlinks) = opts.follow_symlinks {
            query = query.arg("followSymlinks", follow_symlinks);
        }
        Volume {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Use a socket that serves the secret provider protocol.
    ///
    /// # Arguments
    ///
    /// * `socket` - The socket that receives secret lookup requests.
    pub fn secret_provider(&self, socket: impl IntoID<Id>) -> SecretProvider {
        let mut query = self.selection.select("secretProvider");
        query = query.arg_lazy(
            "socket",
            Box::new(move || {
                let socket = socket.clone();
                Box::pin(async move { socket.into_id().await.unwrap().quote() })
            }),
        );
        SecretProvider {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Creates a new secret.
    ///
    /// # Arguments
    ///
    /// * `uri` - The URI of the secret store
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn secret(&self, uri: impl Into<String>) -> Secret {
        let mut query = self.selection.select("secret");
        query = query.arg("uri", uri.into());
        Secret {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Creates a new secret.
    ///
    /// # Arguments
    ///
    /// * `uri` - The URI of the secret store
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn secret_opts<'a>(&self, uri: impl Into<String>, opts: QuerySecretOpts<'a>) -> Secret {
        let mut query = self.selection.select("secret");
        query = query.arg("uri", uri.into());
        if let Some(cache_key) = opts.cache_key {
            query = query.arg("cacheKey", cache_key);
        }
        if let Some(provider) = opts.provider {
            query = query.arg("provider", provider);
        }
        Secret {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Sets a secret given a user defined name to its plaintext and returns the secret.
    /// The plaintext value is limited to a size of 128000 bytes.
    ///
    /// # Arguments
    ///
    /// * `name` - The user defined name for this secret
    /// * `plaintext` - The plaintext of the secret
    pub fn set_secret(&self, name: impl Into<String>, plaintext: impl Into<String>) -> Secret {
        let mut query = self.selection.select("setSecret");
        query = query.arg("name", name.into());
        query = query.arg("plaintext", plaintext.into());
        Secret {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Ask the user a question.
    /// Nothing is asked until an answer is selected from the returned Prompt, in the terminal of the client running the session, which shows who asks: the agent, module and function, as the engine knows them.
    /// Answers are remembered for the session, per asking module, message and kind of answer (and, for a choice, the choices offered).
    /// A module function that asks is never reused for another call, and neither is what it returns: calls on an object it returns are made again for each call of the function.
    ///
    /// # Arguments
    ///
    /// * `message` - The question, as Markdown.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn prompt(&self, message: impl Into<String>) -> Prompt {
        let mut query = self.selection.select("prompt");
        query = query.arg("message", message.into());
        Prompt {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Ask the user a question.
    /// Nothing is asked until an answer is selected from the returned Prompt, in the terminal of the client running the session, which shows who asks: the agent, module and function, as the engine knows them.
    /// Answers are remembered for the session, per asking module, message and kind of answer (and, for a choice, the choices offered).
    /// A module function that asks is never reused for another call, and neither is what it returns: calls on an object it returns are made again for each call of the function.
    ///
    /// # Arguments
    ///
    /// * `message` - The question, as Markdown.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn prompt_opts<'a>(&self, message: impl Into<String>, opts: QueryPromptOpts<'a>) -> Prompt {
        let mut query = self.selection.select("prompt");
        query = query.arg("message", message.into());
        if let Some(key) = opts.key {
            query = query.arg("key", key);
        }
        Prompt {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Queries the host environment.
    pub fn host(&self) -> Host {
        let query = self.selection.select("host");
        Host {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns a file containing an http remote url content.
    ///
    /// # Arguments
    ///
    /// * `url` - HTTP url to get the content from (e.g., "https://docs.dagger.io").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn http(&self, url: impl Into<String>) -> File {
        let mut query = self.selection.select("http");
        query = query.arg("url", url.into());
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns a file containing an http remote url content.
    ///
    /// # Arguments
    ///
    /// * `url` - HTTP url to get the content from (e.g., "https://docs.dagger.io").
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn http_opts<'a>(&self, url: impl Into<String>, opts: QueryHttpOpts<'a>) -> File {
        let mut query = self.selection.select("http");
        query = query.arg("url", url.into());
        if let Some(name) = opts.name {
            query = query.arg("name", name);
        }
        if let Some(permissions) = opts.permissions {
            query = query.arg("permissions", permissions);
        }
        if let Some(checksum) = opts.checksum {
            query = query.arg("checksum", checksum);
        }
        if let Some(auth_header) = opts.auth_header {
            query = query.arg("authHeader", auth_header);
        }
        if let Some(experimental_service_host) = opts.experimental_service_host {
            query = query.arg("experimentalServiceHost", experimental_service_host);
        }
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The default platform of the engine.
    pub async fn default_platform(&self) -> Result<Platform, DaggerError> {
        let query = self.selection.select("defaultPlatform");
        query.execute(self.graphql_client.clone()).await
    }
    /// Allocate a socket listener and return its ID. The SDK registers the server separately.
    pub async fn socket_listener(&self) -> Result<SocketListener, DaggerError> {
        let query = self.selection.select("socketListener");
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(SocketListener {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("SocketListener"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// A service with no endpoints. Add endpoints with Service.withEndpoint.
    pub fn service(&self) -> Service {
        let query = self.selection.select("service");
        Service {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Create a new module source instance from a source ref string
    ///
    /// # Arguments
    ///
    /// * `ref_string` - The string ref representation of the module source
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn module_source(&self, ref_string: impl Into<String>) -> ModuleSource {
        let mut query = self.selection.select("moduleSource");
        query = query.arg("refString", ref_string.into());
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Create a new module source instance from a source ref string
    ///
    /// # Arguments
    ///
    /// * `ref_string` - The string ref representation of the module source
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn module_source_opts<'a>(
        &self,
        ref_string: impl Into<String>,
        opts: QueryModuleSourceOpts<'a>,
    ) -> ModuleSource {
        let mut query = self.selection.select("moduleSource");
        query = query.arg("refString", ref_string.into());
        if let Some(version) = opts.version {
            query = query.arg("version", version);
        }
        if let Some(ref_pin) = opts.ref_pin {
            query = query.arg("refPin", ref_pin);
        }
        if let Some(disable_find_up) = opts.disable_find_up {
            query = query.arg("disableFindUp", disable_find_up);
        }
        if let Some(allow_not_exists) = opts.allow_not_exists {
            query = query.arg("allowNotExists", allow_not_exists);
        }
        if let Some(require_kind) = opts.require_kind {
            query = query.arg("requireKind", require_kind);
        }
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Create a new module.
    pub fn module(&self) -> Module {
        let query = self.selection.select("module");
        Module {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Create a new TypeDef.
    pub fn type_def(&self) -> TypeDef {
        let query = self.selection.select("typeDef");
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Create a code generation result, given a directory containing the generated code.
    pub fn generated_code(&self, code: impl IntoID<Id>) -> GeneratedCode {
        let mut query = self.selection.select("generatedCode");
        query = query.arg_lazy(
            "code",
            Box::new(move || {
                let code = code.clone();
                Box::pin(async move { code.into_id().await.unwrap().quote() })
            }),
        );
        GeneratedCode {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Creates a function.
    ///
    /// # Arguments
    ///
    /// * `name` - Name of the function, in its original format from the implementation language.
    /// * `return_type` - Return type of the function.
    pub fn function(&self, name: impl Into<String>, return_type: impl IntoID<Id>) -> Function {
        let mut query = self.selection.select("function");
        query = query.arg("name", name.into());
        query = query.arg_lazy(
            "returnType",
            Box::new(move || {
                let return_type = return_type.clone();
                Box::pin(async move { return_type.into_id().await.unwrap().quote() })
            }),
        );
        Function {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Creates source map metadata.
    ///
    /// # Arguments
    ///
    /// * `filename` - The filename from the module source.
    /// * `line` - The line number within the filename.
    /// * `column` - The column number within the line.
    pub fn source_map(&self, filename: impl Into<String>, line: isize, column: isize) -> SourceMap {
        let mut query = self.selection.select("sourceMap");
        query = query.arg("filename", filename.into());
        query = query.arg("line", line);
        query = query.arg("column", column);
        SourceMap {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The module currently being served in the session, if any.
    pub fn current_module(&self) -> CurrentModule {
        let query = self.selection.select("currentModule");
        CurrentModule {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The TypeDef representations of the objects currently being served in the session.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn current_type_defs(&self) -> Result<Vec<TypeDef>, DaggerError> {
        let query = self.selection.select("currentTypeDefs");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| TypeDef {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("TypeDef"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// The TypeDef representations of the objects currently being served in the session.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn current_type_defs_opts(
        &self,
        opts: QueryCurrentTypeDefsOpts,
    ) -> Result<Vec<TypeDef>, DaggerError> {
        let mut query = self.selection.select("currentTypeDefs");
        if let Some(return_all_types) = opts.return_all_types {
            query = query.arg("returnAllTypes", return_all_types);
        }
        if let Some(hide_core) = opts.hide_core {
            query = query.arg("hideCore", hide_core);
        }
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| TypeDef {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("TypeDef"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// The FunctionCall context that the SDK caller is currently executing in.
    /// If the caller is not currently executing in a function, this will return an error.
    pub fn current_function_call(&self) -> FunctionCall {
        let query = self.selection.select("currentFunctionCall");
        FunctionCall {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Load the module at the given address and serve its API in the current session.
    /// A local address resolves against the caller's workspace, so a generated client can serve the module it is bound to without reaching for the workspace itself.
    ///
    /// # Arguments
    ///
    /// * `address` - A module address, or an explicit path into the caller's workspace.
    ///
    /// Absolute paths (e.g. "/.dagger/modules/hello") resolve from the workspace root, relative ones (e.g. "./hello") from the workspace cwd.
    ///
    /// Installed module names are not accepted.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn serve_module(&self, address: impl Into<String>) -> Result<Void, DaggerError> {
        let mut query = self.selection.select("serveModule");
        query = query.arg("address", address.into());
        query.execute(self.graphql_client.clone()).await
    }
    /// Load the module at the given address and serve its API in the current session.
    /// A local address resolves against the caller's workspace, so a generated client can serve the module it is bound to without reaching for the workspace itself.
    ///
    /// # Arguments
    ///
    /// * `address` - A module address, or an explicit path into the caller's workspace.
    ///
    /// Absolute paths (e.g. "/.dagger/modules/hello") resolve from the workspace root, relative ones (e.g. "./hello") from the workspace cwd.
    ///
    /// Installed module names are not accepted.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn serve_module_opts<'a>(
        &self,
        address: impl Into<String>,
        opts: QueryServeModuleOpts<'a>,
    ) -> Result<Void, DaggerError> {
        let mut query = self.selection.select("serveModule");
        query = query.arg("address", address.into());
        if let Some(ref_pin) = opts.ref_pin {
            query = query.arg("refPin", ref_pin);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// The object that received the current module function call, as a Node. Errors when there is no current call, or the call is top-level (e.g. a module constructor).
    pub fn current_node(&self) -> NodeClient {
        let query = self.selection.select("currentNode");
        NodeClient {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Create a new error.
    ///
    /// # Arguments
    ///
    /// * `message` - A brief description of the error.
    pub fn error(&self, message: impl Into<String>) -> Error {
        let mut query = self.selection.select("error");
        query = query.arg("message", message.into());
        Error {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The Dagger engine container configuration and state
    pub fn engine(&self) -> Engine {
        let query = self.selection.select("engine");
        Engine {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Dagger Cloud configuration and state
    pub fn cloud(&self) -> Cloud {
        let query = self.selection.select("cloud");
        Cloud {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Initialize a new LLM conversation.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn llm(&self) -> Llm {
        let query = self.selection.select("llm");
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Initialize a new LLM conversation.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn llm_opts<'a>(&self, opts: QueryLlmOpts<'a>) -> Llm {
        let mut query = self.selection.select("llm");
        if let Some(model) = opts.model {
            query = query.arg("model", model);
        }
        if let Some(provider) = opts.provider {
            query = query.arg("provider", provider);
        }
        Llm {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Start an empty run of text and media content, independent of any conversation.
    /// Add blocks with withText, withFile, and withData. A function exposed as an LLM tool can return the content to give the model text and media as the tool's result, e.g. a caption and a screenshot for the model to look at.
    pub fn llm_content(&self) -> LlmContent {
        let query = self.selection.select("llmContent");
        LlmContent {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Look up a live agent by its runtime handle, in this session or any other session of the engine.
    /// The handle is the capability: any client of the engine that holds an agent's handle may address it, as published on its loop span as dagger.io/agent.id. Fails if the handle names no live agent: one that was never spawned or restored, or whose owning session has ended. An agent of this session is found first; otherwise a handle restored into more than one other session is ambiguous, and refused.
    /// The agent still lives in, and dies with, the session that spawned it: messages sent from here are consumed by its loop in that session, and traced there. The returned agent stays bound to that one instance; once its session ends, it names no live agent, even if another session restores the same handle. Verbs that exchange session-bound values with an agent of another session (seed, snapshot, reseed, notify across sessions) are not supported yet: read its conversation with messages, transcript, lastReply and tokenUsage instead. Blocking waits across sessions are not checked for deadlock cycles.
    /// Unlike LLM.agent, which reconstructs an agent value without checking it, this is the checked lookup.
    ///
    /// # Arguments
    ///
    /// * `handle` - The opaque runtime handle minted by the spawn that created the agent.
    pub fn agent(&self, handle: impl Into<String>) -> Agent {
        let mut query = self.selection.select("agent");
        query = query.arg("handle", handle.into());
        Agent {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Initialize a JSON value
    pub fn json(&self) -> JsonValue {
        let query = self.selection.select("json");
        JsonValue {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The engine's identifier naming rules at an engine version.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn naming(&self) -> Naming {
        let query = self.selection.select("naming");
        Naming {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The engine's identifier naming rules at an engine version.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn naming_opts<'a>(&self, opts: QueryNamingOpts<'a>) -> Naming {
        let mut query = self.selection.select("naming");
        if let Some(version) = opts.version {
            query = query.arg("version", version);
        }
        Naming {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Load a GraphQL introspection schema for merging.
    ///
    /// # Arguments
    ///
    /// * `json` - The introspection schema JSON to load.
    pub fn schema(&self, json: Json) -> Schema {
        let mut query = self.selection.select("schema");
        query = query.arg("json", json);
        Schema {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Initialize an environment file
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn env_file(&self) -> EnvFile {
        let query = self.selection.select("envFile");
        EnvFile {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Initialize an environment file
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn env_file_opts(&self, opts: QueryEnvFileOpts) -> EnvFile {
        let mut query = self.selection.select("envFile");
        if let Some(expand) = opts.expand {
            query = query.arg("expand", expand);
        }
        EnvFile {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Resolve external references only.
    pub fn address(&self, value: impl Into<String>) -> Address {
        let mut query = self.selection.select("address");
        query = query.arg("value", value.into());
        Address {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Detect and return the current workspace.
    pub fn current_workspace(&self) -> Workspace {
        let query = self.selection.select("currentWorkspace");
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for Query {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct RemoteGitMirror {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for RemoteGitMirror {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for RemoteGitMirror {
    fn graphql_type() -> &'static str {
        "RemoteGitMirror"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl RemoteGitMirror {
    /// A unique identifier for this RemoteGitMirror.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for RemoteGitMirror {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct SdkConfig {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for SdkConfig {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for SdkConfig {
    fn graphql_type() -> &'static str {
        "SDKConfig"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl SdkConfig {
    /// A unique identifier for this SDKConfig.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Source of the SDK. Either a name of a builtin SDK or a module source ref string pointing to the SDK's implementation.
    pub async fn source(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("source");
        query.execute(self.graphql_client.clone()).await
    }
    /// Whether to start the SDK runtime in debug mode with an interactive terminal.
    pub async fn debug(&self) -> Result<bool, DaggerError> {
        let query = self.selection.select("debug");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for SdkConfig {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct ScalarTypeDef {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for ScalarTypeDef {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for ScalarTypeDef {
    fn graphql_type() -> &'static str {
        "ScalarTypeDef"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl ScalarTypeDef {
    /// A unique identifier for this ScalarTypeDef.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The name of the scalar.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// A doc string for the scalar, if any.
    pub async fn description(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("description");
        query.execute(self.graphql_client.clone()).await
    }
    /// If this ScalarTypeDef is associated with a Module, the name of the module. Unset otherwise.
    pub async fn source_module_name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("sourceModuleName");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for ScalarTypeDef {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Schema {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for Schema {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Schema {
    fn graphql_type() -> &'static str {
        "Schema"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Schema {
    /// A unique identifier for this Schema.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Serialize the schema back to introspection JSON.
    pub async fn contents(&self) -> Result<Json, DaggerError> {
        let query = self.selection.select("contents");
        query.execute(self.graphql_client.clone()).await
    }
    /// Merge a module's introspection-shaped type definitions into the schema, returning the combined schema.
    ///
    /// # Arguments
    ///
    /// * `module_types` - Introspection JSON describing the types the module defines. Object, interface and enum types are appended to the schema, and a constructor field for the module is added to the Query type.
    /// * `module_name` - The name of the module whose types are being merged. Used to stamp the @sourceMap directive and to derive the module's constructor field.
    pub fn merge(&self, module_types: Json, module_name: impl Into<String>) -> Schema {
        let mut query = self.selection.select("merge");
        query = query.arg("moduleTypes", module_types);
        query = query.arg("moduleName", module_name.into());
        Schema {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for Schema {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct SearchResult {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for SearchResult {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for SearchResult {
    fn graphql_type() -> &'static str {
        "SearchResult"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl SearchResult {
    /// A unique identifier for this SearchResult.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The path to the file that matched.
    pub async fn file_path(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("filePath");
        query.execute(self.graphql_client.clone()).await
    }
    /// The first line that matched.
    pub async fn line_number(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("lineNumber");
        query.execute(self.graphql_client.clone()).await
    }
    /// The byte offset of this line within the file.
    pub async fn absolute_offset(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("absoluteOffset");
        query.execute(self.graphql_client.clone()).await
    }
    /// The line content that matched.
    pub async fn matched_lines(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("matchedLines");
        query.execute(self.graphql_client.clone()).await
    }
    /// Sub-match positions and content within the matched lines.
    pub async fn submatches(&self) -> Result<Vec<SearchSubmatch>, DaggerError> {
        let query = self.selection.select("submatches");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| SearchSubmatch {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("SearchSubmatch"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
}
impl Node for SearchResult {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct SearchSubmatch {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for SearchSubmatch {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for SearchSubmatch {
    fn graphql_type() -> &'static str {
        "SearchSubmatch"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl SearchSubmatch {
    /// A unique identifier for this SearchSubmatch.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The matched text.
    pub async fn text(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("text");
        query.execute(self.graphql_client.clone()).await
    }
    /// The match's start offset within the matched lines.
    pub async fn start(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("start");
        query.execute(self.graphql_client.clone()).await
    }
    /// The match's end offset within the matched lines.
    pub async fn end(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("end");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for SearchSubmatch {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Secret {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for Secret {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Secret {
    fn graphql_type() -> &'static str {
        "Secret"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Secret {
    /// A unique identifier for this Secret.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The name of this secret.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// The URI of this secret.
    pub async fn uri(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("uri");
        query.execute(self.graphql_client.clone()).await
    }
    /// The value of this secret.
    pub async fn plaintext(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("plaintext");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for Secret {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct SecretProvider {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for SecretProvider {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for SecretProvider {
    fn graphql_type() -> &'static str {
        "SecretProvider"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl SecretProvider {
    /// A unique identifier for this SecretProvider.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The current client's dedicated secret socket. Custom providers cannot expose their underlying socket.
    pub fn socket(&self) -> Socket {
        let query = self.selection.select("socket");
        Socket {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for SecretProvider {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Service {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ServicePortsOpts {
    /// Return ports declared before startup, including exposed container ports and the Mac desktop VNC port. Returns an empty list for tunnels.
    #[builder(setter(into, strip_option), default)]
    pub declared: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ServiceUpOpts {
    /// Listen on all host interfaces (0.0.0.0). Other machines can then connect to the forwarded ports.
    #[builder(setter(into, strip_option), default)]
    pub all_interfaces: Option<bool>,
    /// List of frontend/backend port mappings to forward.
    /// Frontend is the port accepting traffic on the host, backend is the service port.
    #[builder(setter(into, strip_option), default)]
    pub ports: Option<Vec<PortForward>>,
    /// Bind each tunnel port to a random port on the host.
    #[builder(setter(into, strip_option), default)]
    pub random: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ServiceStopOpts {
    /// Immediately kill the service without waiting for a graceful exit
    #[builder(setter(into, strip_option), default)]
    pub kill: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct ServiceTerminalOpts<'a> {
    #[builder(setter(into, strip_option), default)]
    pub cmd: Option<Vec<&'a str>>,
}
impl IntoID<Id> for Service {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Service {
    fn graphql_type() -> &'static str {
        "Service"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Service {
    /// A unique identifier for this Service.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Forces evaluation of the pipeline in the engine.
    pub async fn sync(&self) -> Result<Service, DaggerError> {
        let query = self.selection.select("sync");
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(Service {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Service"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// Retrieves a hostname which can be used by clients to reach this container.
    pub async fn hostname(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("hostname");
        query.execute(self.graphql_client.clone()).await
    }
    /// Configures a hostname which can be used by clients within the session to reach this container.
    ///
    /// # Arguments
    ///
    /// * `hostname` - The hostname to use.
    pub fn with_hostname(&self, hostname: impl Into<String>) -> Service {
        let mut query = self.selection.select("withHostname");
        query = query.arg("hostname", hostname.into());
        Service {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Retrieves the list of ports provided by the service.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn ports(&self) -> Result<Vec<Port>, DaggerError> {
        let query = self.selection.select("ports");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| Port {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("Port"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Retrieves the list of ports provided by the service.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn ports_opts(&self, opts: ServicePortsOpts) -> Result<Vec<Port>, DaggerError> {
        let mut query = self.selection.select("ports");
        if let Some(declared) = opts.declared {
            query = query.arg("declared", declared);
        }
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| Port {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("Port"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Start the service and wait for its health checks to succeed.
    /// Services bound to a Container do not need to be manually started.
    pub async fn start(&self) -> Result<Service, DaggerError> {
        let query = self.selection.select("start");
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(Service {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Service"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// Creates a tunnel that forwards traffic from the caller's network to this service.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn up(&self) -> Result<Void, DaggerError> {
        let query = self.selection.select("up");
        query.execute(self.graphql_client.clone()).await
    }
    /// Creates a tunnel that forwards traffic from the caller's network to this service.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn up_opts(&self, opts: ServiceUpOpts) -> Result<Void, DaggerError> {
        let mut query = self.selection.select("up");
        if let Some(ports) = opts.ports {
            query = query.arg("ports", ports);
        }
        if let Some(random) = opts.random {
            query = query.arg("random", random);
        }
        if let Some(all_interfaces) = opts.all_interfaces {
            query = query.arg("allInterfaces", all_interfaces);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// Stop the service.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn stop(&self) -> Result<Service, DaggerError> {
        let query = self.selection.select("stop");
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(Service {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Service"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    /// Stop the service.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn stop_opts(&self, opts: ServiceStopOpts) -> Result<Service, DaggerError> {
        let mut query = self.selection.select("stop");
        if let Some(kill) = opts.kill {
            query = query.arg("kill", kill);
        }
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(Service {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Service"),
            graphql_client: self.graphql_client.clone(),
        })
    }
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn terminal(&self) -> Service {
        let query = self.selection.select("terminal");
        Service {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn terminal_opts<'a>(&self, opts: ServiceTerminalOpts<'a>) -> Service {
        let mut query = self.selection.select("terminal");
        if let Some(cmd) = opts.cmd {
            query = query.arg("cmd", cmd);
        }
        Service {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The names of the endpoints.
    pub async fn endpoints(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("endpoints");
        query.execute(self.graphql_client.clone()).await
    }
    /// The endpoint with this name.
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the endpoint. Example: "tcp-80"
    pub fn endpoint_by_name(&self, name: impl Into<String>) -> ServiceEndpoint {
        let mut query = self.selection.select("endpointByName");
        query = query.arg("name", name.into());
        ServiceEndpoint {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The endpoint with this TCP binding port. Fails if no endpoint or more than one endpoint matches.
    ///
    /// # Arguments
    ///
    /// * `port` - The TCP port on the service.
    pub fn endpoint_by_port(&self, port: isize) -> ServiceEndpoint {
        let mut query = self.selection.select("endpointByPort");
        query = query.arg("port", port);
        ServiceEndpoint {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The endpoint with this Unix socket binding path. Fails if no endpoint or more than one endpoint matches.
    ///
    /// # Arguments
    ///
    /// * `path` - The absolute path of the Unix socket on the service.
    pub fn endpoint_by_path(&self, path: impl Into<String>) -> ServiceEndpoint {
        let mut query = self.selection.select("endpointByPath");
        query = query.arg("path", path.into());
        ServiceEndpoint {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Add an endpoint, or replace the endpoint with this name.
    /// The endpoint keeps its backend: services that share endpoints of one container start that container one time.
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the endpoint. Use a-z, 0-9 and hyphens.
    /// * `endpoint` - The endpoint.
    pub fn with_endpoint(&self, name: impl Into<String>, endpoint: impl IntoID<Id>) -> Service {
        let mut query = self.selection.select("withEndpoint");
        query = query.arg("name", name.into());
        query = query.arg_lazy(
            "endpoint",
            Box::new(move || {
                let endpoint = endpoint.clone();
                Box::pin(async move { endpoint.into_id().await.unwrap().quote() })
            }),
        );
        Service {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Rename an endpoint. The new name must not belong to another endpoint.
    ///
    /// # Arguments
    ///
    /// * `old_name` - The current name of the endpoint.
    /// * `new_name` - The new name of the endpoint. Use a-z, 0-9 and hyphens.
    pub fn with_endpoint_name(
        &self,
        old_name: impl Into<String>,
        new_name: impl Into<String>,
    ) -> Service {
        let mut query = self.selection.select("withEndpointName");
        query = query.arg("oldName", old_name.into());
        query = query.arg("newName", new_name.into());
        Service {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Set the TCP binding port of an existing endpoint. The server port stays the same.
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the endpoint.
    /// * `port` - The port. 0 is a random port, only for Host.tunnel.
    pub fn with_tcp_port(&self, name: impl Into<String>, port: isize) -> Service {
        let mut query = self.selection.select("withTcpPort");
        query = query.arg("name", name.into());
        query = query.arg("port", port);
        Service {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Remove the endpoint with this name.
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the endpoint.
    pub fn without_endpoint(&self, name: impl Into<String>) -> Service {
        let mut query = self.selection.select("withoutEndpoint");
        query = query.arg("name", name.into());
        Service {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for Service {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
impl Syncer for Service {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
    fn sync(&self) -> impl core::future::Future<Output = Result<Self, DaggerError>> + Send {
        let query = self.selection.select("sync");
        let proc = self.proc.clone();
        let graphql_client = self.graphql_client.clone();
        async move {
            let id: Id = query.execute(graphql_client.clone()).await?;
            Ok(Self {
                proc,
                selection: query
                    .root()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("Service"),
                graphql_client,
            })
        }
    }
}
#[derive(Clone)]
pub struct ServiceEndpoint {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for ServiceEndpoint {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for ServiceEndpoint {
    fn graphql_type() -> &'static str {
        "ServiceEndpoint"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl ServiceEndpoint {
    /// A unique identifier for this ServiceEndpoint.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The IANA service name of the protocol, for example "http". It gives the URL scheme and the default TCP port.
    pub async fn app_protocol(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("appProtocol");
        query.execute(self.graphql_client.clone()).await
    }
    /// Set the IANA service name of the protocol.
    ///
    /// # Arguments
    ///
    /// * `protocol` - The IANA service name. Example: "http"
    pub fn with_app_protocol(&self, protocol: impl Into<String>) -> ServiceEndpoint {
        let mut query = self.selection.select("withAppProtocol");
        query = query.arg("protocol", protocol.into());
        ServiceEndpoint {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The port of a TCP binding. 0 is a random port. Null is no TCP binding.
    /// Default: the port of the server, or the port of appProtocol.
    pub async fn tcp_port(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("tcpPort");
        query.execute(self.graphql_client.clone()).await
    }
    /// Set the port of a TCP binding.
    ///
    /// # Arguments
    ///
    /// * `port` - The port. 0 is a random port, only for Host.tunnel.
    pub fn with_tcp_port(&self, port: isize) -> ServiceEndpoint {
        let mut query = self.selection.select("withTcpPort");
        query = query.arg("port", port);
        ServiceEndpoint {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Remove the TCP binding.
    pub fn without_tcp_port(&self) -> ServiceEndpoint {
        let query = self.selection.select("withoutTcpPort");
        ServiceEndpoint {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The path of a unix socket binding. Null is no unix socket binding.
    /// Default: the path of the server, for a unix socket.
    pub async fn unix_path(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("unixPath");
        query.execute(self.graphql_client.clone()).await
    }
    /// Set the path of a unix socket binding.
    ///
    /// # Arguments
    ///
    /// * `path` - The absolute path. Example: "/run/docker.sock"
    pub fn with_unix_path(&self, path: impl Into<String>) -> ServiceEndpoint {
        let mut query = self.selection.select("withUnixPath");
        query = query.arg("path", path.into());
        ServiceEndpoint {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Remove the unix socket binding.
    pub fn without_unix_path(&self) -> ServiceEndpoint {
        let query = self.selection.select("withoutUnixPath");
        ServiceEndpoint {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// How a binding can forward the endpoint. Default: ANY_PROTOCOL. A UDP port is always IP.
    pub async fn forward_level(&self) -> Result<ForwardLevel, DaggerError> {
        let query = self.selection.select("forwardLevel");
        query.execute(self.graphql_client.clone()).await
    }
    /// Set how a binding can forward the endpoint. A setting that breaks the level fails.
    ///
    /// # Arguments
    ///
    /// * `level` - The forward level.
    pub fn with_forward_level(&self, level: ForwardLevel) -> ServiceEndpoint {
        let mut query = self.selection.select("withForwardLevel");
        query = query.arg("level", level);
        ServiceEndpoint {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The socket of the endpoint. Connect to it from native code, or mount it with Container.withUnixSocket.
    /// It fails at the forward level IP.
    pub fn socket(&self) -> Socket {
        let query = self.selection.select("socket");
        Socket {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for ServiceEndpoint {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Socket {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for Socket {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Socket {
    fn graphql_type() -> &'static str {
        "Socket"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Socket {
    /// A unique identifier for this Socket.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// An endpoint that connects to this socket. Add it to a service with Service.withEndpoint.
    pub fn as_service_endpoint(&self) -> ServiceEndpoint {
        let query = self.selection.select("asServiceEndpoint");
        ServiceEndpoint {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for Socket {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct SocketListener {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for SocketListener {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for SocketListener {
    fn graphql_type() -> &'static str {
        "SocketListener"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl SocketListener {
    /// A unique identifier for this SocketListener.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The socket that clients can connect to. It does not grant the right to serve.
    pub fn socket(&self) -> Socket {
        let query = self.selection.select("socket");
        Socket {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for SocketListener {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct SourceMap {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for SourceMap {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for SourceMap {
    fn graphql_type() -> &'static str {
        "SourceMap"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl SourceMap {
    /// A unique identifier for this SourceMap.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The module dependency this was declared in.
    pub async fn module(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("module");
        query.execute(self.graphql_client.clone()).await
    }
    /// The filename from the module source.
    pub async fn filename(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("filename");
        query.execute(self.graphql_client.clone()).await
    }
    /// The line number within the filename.
    pub async fn line(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("line");
        query.execute(self.graphql_client.clone()).await
    }
    /// The column number within the line.
    pub async fn column(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("column");
        query.execute(self.graphql_client.clone()).await
    }
    /// The URL to the file, if any. This can be used to link to the source map in the browser.
    pub async fn url(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("url");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for SourceMap {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Stat {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for Stat {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Stat {
    fn graphql_type() -> &'static str {
        "Stat"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Stat {
    /// A unique identifier for this Stat.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// file size
    pub async fn size(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("size");
        query.execute(self.graphql_client.clone()).await
    }
    /// file name
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// file type
    pub async fn file_type(&self) -> Result<FileType, DaggerError> {
        let query = self.selection.select("fileType");
        query.execute(self.graphql_client.clone()).await
    }
    /// permission bits
    pub async fn permissions(&self) -> Result<isize, DaggerError> {
        let query = self.selection.select("permissions");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for Stat {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Terminal {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for Terminal {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Terminal {
    fn graphql_type() -> &'static str {
        "Terminal"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Terminal {
    /// A unique identifier for this Terminal.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Forces evaluation of the pipeline in the engine.
    /// It doesn't run the default command if no exec has been set.
    pub async fn sync(&self) -> Result<Terminal, DaggerError> {
        let query = self.selection.select("sync");
        let id: Id = query.execute(self.graphql_client.clone()).await?;
        Ok(Terminal {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("Terminal"),
            graphql_client: self.graphql_client.clone(),
        })
    }
}
impl Node for Terminal {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
impl Syncer for Terminal {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
    fn sync(&self) -> impl core::future::Future<Output = Result<Self, DaggerError>> + Send {
        let query = self.selection.select("sync");
        let proc = self.proc.clone();
        let graphql_client = self.graphql_client.clone();
        async move {
            let id: Id = query.execute(graphql_client.clone()).await?;
            Ok(Self {
                proc,
                selection: query
                    .root()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("Terminal"),
                graphql_client,
            })
        }
    }
}
#[derive(Clone)]
pub struct TypeDef {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct TypeDefWithScalarOpts<'a> {
    #[builder(setter(into, strip_option), default)]
    pub description: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct TypeDefWithObjectOpts<'a> {
    #[builder(setter(into, strip_option), default)]
    pub deprecated: Option<&'a str>,
    #[builder(setter(into, strip_option), default)]
    pub description: Option<&'a str>,
    #[builder(setter(into, strip_option), default)]
    pub source_map: Option<Id>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct TypeDefWithInterfaceOpts<'a> {
    #[builder(setter(into, strip_option), default)]
    pub description: Option<&'a str>,
    #[builder(setter(into, strip_option), default)]
    pub source_map: Option<Id>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct TypeDefWithFieldOpts<'a> {
    /// If deprecated, the reason or migration path.
    #[builder(setter(into, strip_option), default)]
    pub deprecated: Option<&'a str>,
    /// A doc string for the field, if any
    #[builder(setter(into, strip_option), default)]
    pub description: Option<&'a str>,
    /// The source map for the field definition.
    #[builder(setter(into, strip_option), default)]
    pub source_map: Option<Id>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct TypeDefWithEnumOpts<'a> {
    /// A doc string for the enum, if any
    #[builder(setter(into, strip_option), default)]
    pub description: Option<&'a str>,
    /// The source map for the enum definition.
    #[builder(setter(into, strip_option), default)]
    pub source_map: Option<Id>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct TypeDefWithEnumValueOpts<'a> {
    /// If deprecated, the reason or migration path.
    #[builder(setter(into, strip_option), default)]
    pub deprecated: Option<&'a str>,
    /// A doc string for the value, if any
    #[builder(setter(into, strip_option), default)]
    pub description: Option<&'a str>,
    /// The source map for the enum value definition.
    #[builder(setter(into, strip_option), default)]
    pub source_map: Option<Id>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct TypeDefWithEnumMemberOpts<'a> {
    /// If deprecated, the reason or migration path.
    #[builder(setter(into, strip_option), default)]
    pub deprecated: Option<&'a str>,
    /// A doc string for the member, if any
    #[builder(setter(into, strip_option), default)]
    pub description: Option<&'a str>,
    /// The source map for the enum member definition.
    #[builder(setter(into, strip_option), default)]
    pub source_map: Option<Id>,
    /// The value of the member in the enum
    #[builder(setter(into, strip_option), default)]
    pub value: Option<&'a str>,
}
impl IntoID<Id> for TypeDef {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for TypeDef {
    fn graphql_type() -> &'static str {
        "TypeDef"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl TypeDef {
    /// A unique identifier for this TypeDef.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Mark this object as a collection.
    pub fn with_collection(&self) -> TypeDef {
        let query = self.selection.select("withCollection");
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Select the stored keys field for this collection.
    pub fn with_collection_keys(&self, name: impl Into<String>) -> TypeDef {
        let mut query = self.selection.select("withCollectionKeys");
        query = query.arg("name", name.into());
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Select the item lookup function for this collection.
    pub fn with_collection_get(&self, name: impl Into<String>) -> TypeDef {
        let mut query = self.selection.select("withCollectionGet");
        query = query.arg("name", name.into());
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Select the field that receives changes from the original collection.
    pub fn with_collection_delta(&self, name: impl Into<String>) -> TypeDef {
        let mut query = self.selection.select("withCollectionDelta");
        query = query.arg("name", name.into());
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Collection metadata, or null if this object is not a collection.
    pub async fn as_collection(&self) -> Result<Option<CollectionTypeDef>, DaggerError> {
        let query = self.selection.select("asCollection");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| CollectionTypeDef {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("CollectionTypeDef"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// The canonical non-optional name of the type.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// The kind of type this is (e.g. primitive, list, object).
    pub async fn kind(&self) -> Result<TypeDefKind, DaggerError> {
        let query = self.selection.select("kind");
        query.execute(self.graphql_client.clone()).await
    }
    /// Whether this type can be set to null. Defaults to false.
    pub async fn optional(&self) -> Result<bool, DaggerError> {
        let query = self.selection.select("optional");
        query.execute(self.graphql_client.clone()).await
    }
    /// Sets whether this type can be set to null.
    pub fn with_optional(&self, optional: bool) -> TypeDef {
        let mut query = self.selection.select("withOptional");
        query = query.arg("optional", optional);
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Sets the kind of the type.
    pub fn with_kind(&self, kind: TypeDefKind) -> TypeDef {
        let mut query = self.selection.select("withKind");
        query = query.arg("kind", kind);
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns a TypeDef of kind Scalar with the provided name.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_scalar(&self, name: impl Into<String>) -> TypeDef {
        let mut query = self.selection.select("withScalar");
        query = query.arg("name", name.into());
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns a TypeDef of kind Scalar with the provided name.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_scalar_opts<'a>(
        &self,
        name: impl Into<String>,
        opts: TypeDefWithScalarOpts<'a>,
    ) -> TypeDef {
        let mut query = self.selection.select("withScalar");
        query = query.arg("name", name.into());
        if let Some(description) = opts.description {
            query = query.arg("description", description);
        }
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns a TypeDef of kind List with the provided type for its elements.
    pub fn with_list_of(&self, element_type: impl IntoID<Id>) -> TypeDef {
        let mut query = self.selection.select("withListOf");
        query = query.arg_lazy(
            "elementType",
            Box::new(move || {
                let element_type = element_type.clone();
                Box::pin(async move { element_type.into_id().await.unwrap().quote() })
            }),
        );
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns a TypeDef of kind Object with the provided name.
    /// Note that an object's fields and functions may be omitted if the intent is only to refer to an object. This is how functions are able to return their own object, or any other circular reference.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_object(&self, name: impl Into<String>) -> TypeDef {
        let mut query = self.selection.select("withObject");
        query = query.arg("name", name.into());
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns a TypeDef of kind Object with the provided name.
    /// Note that an object's fields and functions may be omitted if the intent is only to refer to an object. This is how functions are able to return their own object, or any other circular reference.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_object_opts<'a>(
        &self,
        name: impl Into<String>,
        opts: TypeDefWithObjectOpts<'a>,
    ) -> TypeDef {
        let mut query = self.selection.select("withObject");
        query = query.arg("name", name.into());
        if let Some(description) = opts.description {
            query = query.arg("description", description);
        }
        if let Some(source_map) = opts.source_map {
            query = query.arg("sourceMap", source_map);
        }
        if let Some(deprecated) = opts.deprecated {
            query = query.arg("deprecated", deprecated);
        }
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns a TypeDef of kind Interface with the provided name.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_interface(&self, name: impl Into<String>) -> TypeDef {
        let mut query = self.selection.select("withInterface");
        query = query.arg("name", name.into());
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns a TypeDef of kind Interface with the provided name.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_interface_opts<'a>(
        &self,
        name: impl Into<String>,
        opts: TypeDefWithInterfaceOpts<'a>,
    ) -> TypeDef {
        let mut query = self.selection.select("withInterface");
        query = query.arg("name", name.into());
        if let Some(description) = opts.description {
            query = query.arg("description", description);
        }
        if let Some(source_map) = opts.source_map {
            query = query.arg("sourceMap", source_map);
        }
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Adds a static field for an Object TypeDef, failing if the type is not an object.
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the field in the object
    /// * `type_def` - The type of the field
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_field(&self, name: impl Into<String>, type_def: impl IntoID<Id>) -> TypeDef {
        let mut query = self.selection.select("withField");
        query = query.arg("name", name.into());
        query = query.arg_lazy(
            "typeDef",
            Box::new(move || {
                let type_def = type_def.clone();
                Box::pin(async move { type_def.into_id().await.unwrap().quote() })
            }),
        );
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Adds a static field for an Object TypeDef, failing if the type is not an object.
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the field in the object
    /// * `type_def` - The type of the field
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_field_opts<'a>(
        &self,
        name: impl Into<String>,
        type_def: impl IntoID<Id>,
        opts: TypeDefWithFieldOpts<'a>,
    ) -> TypeDef {
        let mut query = self.selection.select("withField");
        query = query.arg("name", name.into());
        query = query.arg_lazy(
            "typeDef",
            Box::new(move || {
                let type_def = type_def.clone();
                Box::pin(async move { type_def.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(description) = opts.description {
            query = query.arg("description", description);
        }
        if let Some(source_map) = opts.source_map {
            query = query.arg("sourceMap", source_map);
        }
        if let Some(deprecated) = opts.deprecated {
            query = query.arg("deprecated", deprecated);
        }
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Adds a function for an Object or Interface TypeDef, failing if the type is not one of those kinds.
    pub fn with_function(&self, function: impl IntoID<Id>) -> TypeDef {
        let mut query = self.selection.select("withFunction");
        query = query.arg_lazy(
            "function",
            Box::new(move || {
                let function = function.clone();
                Box::pin(async move { function.into_id().await.unwrap().quote() })
            }),
        );
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Adds a function for constructing a new instance of an Object TypeDef, failing if the type is not an object.
    pub fn with_constructor(&self, function: impl IntoID<Id>) -> TypeDef {
        let mut query = self.selection.select("withConstructor");
        query = query.arg_lazy(
            "function",
            Box::new(move || {
                let function = function.clone();
                Box::pin(async move { function.into_id().await.unwrap().quote() })
            }),
        );
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns a TypeDef of kind Enum with the provided name.
    /// Note that an enum's values may be omitted if the intent is only to refer to an enum. This is how functions are able to return their own, or any other circular reference.
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the enum
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_enum(&self, name: impl Into<String>) -> TypeDef {
        let mut query = self.selection.select("withEnum");
        query = query.arg("name", name.into());
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns a TypeDef of kind Enum with the provided name.
    /// Note that an enum's values may be omitted if the intent is only to refer to an enum. This is how functions are able to return their own, or any other circular reference.
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the enum
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_enum_opts<'a>(
        &self,
        name: impl Into<String>,
        opts: TypeDefWithEnumOpts<'a>,
    ) -> TypeDef {
        let mut query = self.selection.select("withEnum");
        query = query.arg("name", name.into());
        if let Some(description) = opts.description {
            query = query.arg("description", description);
        }
        if let Some(source_map) = opts.source_map {
            query = query.arg("sourceMap", source_map);
        }
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Adds a static value for an Enum TypeDef, failing if the type is not an enum.
    ///
    /// # Arguments
    ///
    /// * `value` - The name of the value in the enum
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_enum_value(&self, value: impl Into<String>) -> TypeDef {
        let mut query = self.selection.select("withEnumValue");
        query = query.arg("value", value.into());
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Adds a static value for an Enum TypeDef, failing if the type is not an enum.
    ///
    /// # Arguments
    ///
    /// * `value` - The name of the value in the enum
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_enum_value_opts<'a>(
        &self,
        value: impl Into<String>,
        opts: TypeDefWithEnumValueOpts<'a>,
    ) -> TypeDef {
        let mut query = self.selection.select("withEnumValue");
        query = query.arg("value", value.into());
        if let Some(description) = opts.description {
            query = query.arg("description", description);
        }
        if let Some(source_map) = opts.source_map {
            query = query.arg("sourceMap", source_map);
        }
        if let Some(deprecated) = opts.deprecated {
            query = query.arg("deprecated", deprecated);
        }
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Adds a static value for an Enum TypeDef, failing if the type is not an enum.
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the member in the enum
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_enum_member(&self, name: impl Into<String>) -> TypeDef {
        let mut query = self.selection.select("withEnumMember");
        query = query.arg("name", name.into());
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Adds a static value for an Enum TypeDef, failing if the type is not an enum.
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the member in the enum
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_enum_member_opts<'a>(
        &self,
        name: impl Into<String>,
        opts: TypeDefWithEnumMemberOpts<'a>,
    ) -> TypeDef {
        let mut query = self.selection.select("withEnumMember");
        query = query.arg("name", name.into());
        if let Some(value) = opts.value {
            query = query.arg("value", value);
        }
        if let Some(description) = opts.description {
            query = query.arg("description", description);
        }
        if let Some(source_map) = opts.source_map {
            query = query.arg("sourceMap", source_map);
        }
        if let Some(deprecated) = opts.deprecated {
            query = query.arg("deprecated", deprecated);
        }
        TypeDef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// If kind is LIST, the list-specific type definition. If kind is not LIST, this will be null.
    pub async fn as_list(&self) -> Result<Option<ListTypeDef>, DaggerError> {
        let query = self.selection.select("asList");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| ListTypeDef {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("ListTypeDef"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// If kind is OBJECT, the object-specific type definition. If kind is not OBJECT, this will be null.
    pub async fn as_object(&self) -> Result<Option<ObjectTypeDef>, DaggerError> {
        let query = self.selection.select("asObject");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| ObjectTypeDef {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("ObjectTypeDef"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// If kind is INTERFACE, the interface-specific type definition. If kind is not INTERFACE, this will be null.
    pub async fn as_interface(&self) -> Result<Option<InterfaceTypeDef>, DaggerError> {
        let query = self.selection.select("asInterface");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| InterfaceTypeDef {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("InterfaceTypeDef"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// If kind is INPUT, the input-specific type definition. If kind is not INPUT, this will be null.
    pub async fn as_input(&self) -> Result<Option<InputTypeDef>, DaggerError> {
        let query = self.selection.select("asInput");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| InputTypeDef {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("InputTypeDef"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// If kind is SCALAR, the scalar-specific type definition. If kind is not SCALAR, this will be null.
    pub async fn as_scalar(&self) -> Result<Option<ScalarTypeDef>, DaggerError> {
        let query = self.selection.select("asScalar");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| ScalarTypeDef {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("ScalarTypeDef"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// If kind is ENUM, the enum-specific type definition. If kind is not ENUM, this will be null.
    pub async fn as_enum(&self) -> Result<Option<EnumTypeDef>, DaggerError> {
        let query = self.selection.select("asEnum");
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| EnumTypeDef {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("EnumTypeDef"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
}
impl Node for TypeDef {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Volume {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for Volume {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Volume {
    fn graphql_type() -> &'static str {
        "Volume"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Volume {
    /// A unique identifier for this Volume.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for Volume {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct Workspace {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceMigrateModuleOpts<'a> {
    /// Module directory. Relative paths start at the workspace cwd; absolute paths start at the workspace root.
    #[builder(setter(into, strip_option), default)]
    pub path: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceCompareCommitsFromOpts<'a> {
    /// Full lowercase commit hashes or unambiguous lowercase hex prefixes (4-40 characters) to select, in any order. Prefixes resolve against the frozen source's Git objects and are recorded as full hashes; duplicate selections after resolution are rejected. Empty selects all new source commits. Selected commits must be within the source's latest 10000 commits.
    #[builder(setter(into, strip_option), default)]
    pub commits: Option<Vec<&'a str>>,
    /// Maximum commits in either differing history, from 1 to 1000. Exceeding the limit fails; nothing is silently omitted.
    #[builder(setter(into, strip_option), default)]
    pub max_commits: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceWithCommitsFromOpts<'a> {
    /// Full lowercase commit hashes or unambiguous lowercase hex prefixes (4-40 characters) to select, in any order. Prefixes resolve against the frozen source's Git objects and are recorded as full hashes; duplicate selections after resolution are rejected. Empty selects all new source commits. Selected commits must be within the source's latest 10000 commits.
    #[builder(setter(into, strip_option), default)]
    pub commits: Option<Vec<&'a str>>,
    /// Maximum commits in either differing history, from 1 to 1000. Exceeding the limit fails; nothing is silently omitted.
    #[builder(setter(into, strip_option), default)]
    pub max_commits: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceWithCommitOpts<'a> {
    /// Author and committer email. Defaults to git config user.email in the calling client's working directory, otherwise dagger@localhost. A module or agent gets that default only with the owner's approval, otherwise <agent>@<trace ID>.
    #[builder(setter(into, strip_option), default)]
    pub author_email: Option<&'a str>,
    /// Author and committer name. Defaults to git config user.name in the calling client's working directory, otherwise Dagger. A module or agent gets that default only with the owner's approval, otherwise the asking agent's name.
    #[builder(setter(into, strip_option), default)]
    pub author_name: Option<&'a str>,
    /// Add a Signed-off-by trailer using the commit author's name and email.
    #[builder(setter(into, strip_option), default)]
    pub signoff: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceWithResetOpts {
    /// Discard uncommitted changes, resetting the working tree to the commit.
    #[builder(setter(into, strip_option), default)]
    pub hard: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceDirectoryOpts<'a> {
    /// Exclude artifacts that match the given pattern (e.g., ["node_modules/", ".git*"]).
    #[builder(setter(into, strip_option), default)]
    pub exclude: Option<Vec<&'a str>>,
    /// Apply .gitignore filter rules inside the directory.
    #[builder(setter(into, strip_option), default)]
    pub gitignore: Option<bool>,
    /// Include only artifacts that match the given pattern (e.g., ["app/", "package.*"]).
    #[builder(setter(into, strip_option), default)]
    pub include: Option<Vec<&'a str>>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceSearchOpts<'a> {
    /// Allow the . pattern to match newlines in multiline mode.
    #[builder(setter(into, strip_option), default)]
    pub dotall: Option<bool>,
    /// Only return matching files, not lines and content
    #[builder(setter(into, strip_option), default)]
    pub files_only: Option<bool>,
    /// Glob patterns to match (e.g., "*.md")
    #[builder(setter(into, strip_option), default)]
    pub globs: Option<Vec<&'a str>>,
    /// Enable case-insensitive matching.
    #[builder(setter(into, strip_option), default)]
    pub insensitive: Option<bool>,
    /// Limit the number of results to return.
    /// Without a limit, a search matching more than 2000 results fails; a limit replaces that cap, truncating the results instead. Either way, a search whose results (paths, matched lines and submatches) exceed about 8 MiB fails.
    #[builder(setter(into, strip_option), default)]
    pub limit: Option<isize>,
    /// Interpret the pattern as a literal string instead of a regular expression.
    #[builder(setter(into, strip_option), default)]
    pub literal: Option<bool>,
    /// Enable searching across multiple lines.
    #[builder(setter(into, strip_option), default)]
    pub multiline: Option<bool>,
    /// Directory or file paths to search
    #[builder(setter(into, strip_option), default)]
    pub paths: Option<Vec<&'a str>>,
    /// Skip hidden files (files starting with .).
    #[builder(setter(into, strip_option), default)]
    pub skip_hidden: Option<bool>,
    /// Honor .gitignore, .ignore, and .rgignore files.
    #[builder(setter(into, strip_option), default)]
    pub skip_ignored: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceFindUpOpts<'a> {
    /// Path to start the search from. Relative paths resolve from the workspace cwd; absolute paths resolve from the workspace root.
    #[builder(setter(into, strip_option), default)]
    pub from: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceFindRootsOpts<'a> {
    /// Glob patterns pruning the walk below start (e.g. ["**/node_modules/**"]).
    #[builder(setter(into, strip_option), default)]
    pub exclude: Option<Vec<&'a str>>,
    /// Directory to start from. Relative paths resolve from the workspace cwd.
    #[builder(setter(into, strip_option), default)]
    pub start: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceWithNewFileOpts {
    /// Permissions of the new file.
    #[builder(setter(into, strip_option), default)]
    pub permissions: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceWithFileOpts {
    /// Permissions of the added file. Defaults to the source file permissions.
    #[builder(setter(into, strip_option), default)]
    pub permissions: Option<isize>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceWithPatchFileOpts {
    /// How to handle hunks that no longer apply to the target content: fail (default), or apply what fits and leave git-style conflict markers where it doesn't.
    #[builder(setter(into, strip_option), default)]
    pub on_conflict: Option<PatchConflict>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceWithModuleOpts<'a> {
    /// Write to the workspace config directory at the workspace cwd.
    #[builder(setter(into, strip_option), default)]
    pub here: Option<bool>,
    /// Override name for the installed module entry.
    #[builder(setter(into, strip_option), default)]
    pub name: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceWithoutModuleOpts {
    /// Write to the workspace config directory at the workspace cwd.
    #[builder(setter(into, strip_option), default)]
    pub here: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceWithSdkOpts<'a> {
    /// Optional override for the SDK name conventionally derived from the installed module name.
    #[builder(setter(into, strip_option), default)]
    pub as_sdk_name: Option<&'a str>,
    /// Write to the workspace config directory at the workspace cwd.
    #[builder(setter(into, strip_option), default)]
    pub here: Option<bool>,
    /// Override name for the installed SDK entry.
    #[builder(setter(into, strip_option), default)]
    pub name: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceWithoutSdkOpts {
    /// Write to the workspace config directory at the workspace cwd.
    #[builder(setter(into, strip_option), default)]
    pub here: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceWithInitModuleOpts<'a> {
    /// Compatibility alias for main.
    #[builder(setter(into, strip_option), default)]
    pub entrypoint: Option<bool>,
    /// Install the module. When omitted, install only if path is omitted.
    #[builder(setter(into, strip_option), default)]
    pub install: Option<bool>,
    /// Select this module as the workspace main and install it. False prevents automatic selection. When omitted, select only if both path and name are omitted and the module is installed.
    #[builder(setter(into, strip_option), default)]
    pub main: Option<bool>,
    /// Module name. The engine infers it from path, the active config file, or the workspace root when omitted.
    #[builder(setter(into, strip_option), default)]
    pub name: Option<&'a str>,
    /// Module path relative to the workspace cwd, or an absolute workspace path. Defaults to .dagger/modules/<name> beside the active workspace config.
    #[builder(setter(into, strip_option), default)]
    pub path: Option<&'a str>,
    /// Explicit SDK-module constructor setting overrides for this scope.
    #[builder(setter(into, strip_option), default)]
    pub settings: Option<Json>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceWithClientOpts<'a> {
    /// Optional SDK name. Inspect all installed SDKs when omitted.
    #[builder(setter(into, strip_option), default)]
    pub sdk: Option<&'a str>,
    /// Explicit SDK-module constructor setting overrides for this scope. Requires an explicit SDK name.
    #[builder(setter(into, strip_option), default)]
    pub settings: Option<Json>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceWithoutClientOpts<'a> {
    /// Optional SDK name. Search all installed SDKs when omitted.
    #[builder(setter(into, strip_option), default)]
    pub sdk: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceWithUpdatedClientsOpts<'a> {
    /// Select clients in every scope instead of only the scopes containing the workspace cwd.
    #[builder(setter(into, strip_option), default)]
    pub all: Option<bool>,
    /// Recorded client targets to update. All targets in the selected scopes are updated when omitted.
    #[builder(setter(into, strip_option), default)]
    pub modules: Option<Vec<&'a str>>,
    /// Optional SDK name. All installed SDK modules are selected when omitted.
    #[builder(setter(into, strip_option), default)]
    pub sdk: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceWithConfigValueOpts<'a> {
    /// Write to the workspace config directory at the workspace cwd.
    #[builder(setter(into, strip_option), default)]
    pub here: Option<bool>,
    /// List value to set. Elements are stored verbatim, with no auto-detection. Mutually exclusive with value.
    #[builder(setter(into, strip_option), default)]
    pub values: Option<Vec<&'a str>>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceWithoutConfigValueOpts {
    /// Write to the workspace config directory at the workspace cwd.
    #[builder(setter(into, strip_option), default)]
    pub here: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceWithConfigEnvOpts {
    /// Write to the workspace config directory at the workspace cwd.
    #[builder(setter(into, strip_option), default)]
    pub here: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceWithoutConfigEnvOpts {
    /// Write to the workspace config directory at the workspace cwd.
    #[builder(setter(into, strip_option), default)]
    pub here: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceWithUpdatedLockOpts {
    /// Do not regenerate SDK client scopes.
    #[builder(setter(into, strip_option), default)]
    pub no_generate: Option<bool>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceWithUpdatedModulesOpts<'a> {
    /// Installed module names or sources. A version suffix sets a new request. An empty list refreshes all installed modules.
    #[builder(setter(into, strip_option), default)]
    pub names: Option<Vec<&'a str>>,
    /// New source for exactly one selected module. Resolved like an install source. Cannot be combined with a version or a version suffix.
    #[builder(setter(into, strip_option), default)]
    pub source: Option<&'a str>,
    /// New version request for exactly one selected module. Cannot be combined with a version suffix.
    #[builder(setter(into, strip_option), default)]
    pub version: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceChangesOpts {
    /// An earlier workspace state to compare against.
    #[builder(setter(into, strip_option), default)]
    pub from: Option<Id>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceExportOpts<'a> {
    /// Earlier workspace state to compare against. For Git integration, live inputs are snapshotted at export time; use a snapshot to retain the baseline of a previous export.
    #[builder(setter(into, strip_option), default)]
    pub from: Option<Id>,
    /// Destination checkout path on the calling client. Relative paths start at the client's working directory. Omit to use the calling client's current local workspace root.
    #[builder(setter(into, strip_option), default)]
    pub path: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceConfigReadOpts<'a> {
    /// Include the selected environment, user overrides, and legacy workspace settings.
    #[builder(setter(into, strip_option), default)]
    pub effective: Option<bool>,
    /// Dotted key path (e.g. modules.greeter.source). Empty for full config.
    #[builder(setter(into, strip_option), default)]
    pub key: Option<&'a str>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceArtifactsOpts<'a> {
    /// Include whole matrix addresses or path patterns. A path selects itself and its children.
    #[builder(setter(into, strip_option), default)]
    pub include: Option<Vec<&'a str>>,
}
#[derive(Builder, Debug, PartialEq)]
pub struct WorkspaceMigrateOpts<'a> {
    /// Additional local modules to migrate. Relative paths start at the workspace cwd; absolute paths start at the workspace root.
    #[builder(setter(into, strip_option), default)]
    pub modules: Option<Vec<&'a str>>,
}
impl IntoID<Id> for Workspace {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for Workspace {
    fn graphql_type() -> &'static str {
        "Workspace"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl Workspace {
    /// A unique identifier for this Workspace.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Resolve an address in this workspace.
    /// A DAG address (dag://<path>) selects exactly one workspace artifact: artifacts.filterUri(value).one(). Its typed loaders use that artifact and never fall back to external resolution.
    /// A value without the dag:// scheme keeps its external meaning, such as a container image reference.
    /// The Address retains this workspace across module calls and ID reloads.
    ///
    /// # Arguments
    ///
    /// * `value` - A DAG address, or an external reference.
    pub fn resolve(&self, value: impl Into<String>) -> Address {
        let mut query = self.selection.select("resolve");
        query = query.arg("value", value.into());
        Address {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a native configuration, without changing an existing configuration.
    /// Fail if legacy configuration needs workspace migration.
    pub fn with_initialized(&self) -> Workspace {
        let query = self.selection.select("withInitialized");
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Plan migration of one local module without migrating its dependencies or creating a workspace configuration.
    /// Include SDK registration when a workspace configuration exists and remove obsolete generated-file ignore rules.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn migrate_module(&self) -> WorkspaceMigration {
        let query = self.selection.select("migrateModule");
        WorkspaceMigration {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Plan migration of one local module without migrating its dependencies or creating a workspace configuration.
    /// Include SDK registration when a workspace configuration exists and remove obsolete generated-file ignore rules.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn migrate_module_opts<'a>(
        &self,
        opts: WorkspaceMigrateModuleOpts<'a>,
    ) -> WorkspaceMigration {
        let mut query = self.selection.select("migrateModule");
        if let Some(path) = opts.path {
            query = query.arg("path", path);
        }
        WorkspaceMigration {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Preview which source commits withCommitsFrom would apply, skip, or report as conflicting.
    /// Results are ordered oldest first and account for earlier applicable commits in the same preview. The preview does not apply commits or write to the checkout.
    /// A local receiver is snapshotted automatically; untracked files require interactive approval. Source uncommitted changes are ignored. Exceeding maxCommits fails rather than returning a partial preview. Divergent merge commits require manual integration.
    ///
    /// # Arguments
    ///
    /// * `source` - Git-backed source workspace. For a local checkout, call snapshot on the source first and pass the returned workspace.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn compare_commits_from(
        &self,
        source: impl IntoID<Id>,
    ) -> Result<Vec<WorkspaceCommitPick>, DaggerError> {
        let mut query = self.selection.select("compareCommitsFrom");
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| WorkspaceCommitPick {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("WorkspaceCommitPick"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Preview which source commits withCommitsFrom would apply, skip, or report as conflicting.
    /// Results are ordered oldest first and account for earlier applicable commits in the same preview. The preview does not apply commits or write to the checkout.
    /// A local receiver is snapshotted automatically; untracked files require interactive approval. Source uncommitted changes are ignored. Exceeding maxCommits fails rather than returning a partial preview. Divergent merge commits require manual integration.
    ///
    /// # Arguments
    ///
    /// * `source` - Git-backed source workspace. For a local checkout, call snapshot on the source first and pass the returned workspace.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn compare_commits_from_opts<'a>(
        &self,
        source: impl IntoID<Id>,
        opts: WorkspaceCompareCommitsFromOpts<'a>,
    ) -> Result<Vec<WorkspaceCommitPick>, DaggerError> {
        let mut query = self.selection.select("compareCommitsFrom");
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(commits) = opts.commits {
            query = query.arg("commits", commits);
        }
        if let Some(max_commits) = opts.max_commits {
            query = query.arg("maxCommits", max_commits);
        }
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| WorkspaceCommitPick {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("WorkspaceCommitPick"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Integrate source commits into this workspace and return the result, preserving this workspace's uncommitted changes and metadata.
    /// Fast-forward when the selected commits include all new ancestors of their tip; otherwise cherry-pick them oldest first. Already integrated commits and patches already present are skipped. Any conflict fails the operation. Source uncommitted changes are not transferred; merge them explicitly if needed. Use compareCommitsFrom to preview the integration.
    /// A local receiver is snapshotted automatically; untracked files require interactive approval. The checkout is not modified. Export the result with an explicit path to write it to a checkout.
    /// Cherry-picks preserve the source author and author date, use the calling client's Git config for committer identity, and reuse the source committer date for reproducible hashes. When a module or an agent pulls, that identity is used only with the owner's approval, otherwise the commits are attributed to the agent that asked (see withCommit); a fast-forward commits nothing and needs no committer. Origin trailers track cherry-picked commits. Divergent merge commits require manual integration.
    ///
    /// # Arguments
    ///
    /// * `source` - Git-backed source workspace. For a local checkout, call snapshot on the source first and pass the returned workspace.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_commits_from(&self, source: impl IntoID<Id>) -> Workspace {
        let mut query = self.selection.select("withCommitsFrom");
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Integrate source commits into this workspace and return the result, preserving this workspace's uncommitted changes and metadata.
    /// Fast-forward when the selected commits include all new ancestors of their tip; otherwise cherry-pick them oldest first. Already integrated commits and patches already present are skipped. Any conflict fails the operation. Source uncommitted changes are not transferred; merge them explicitly if needed. Use compareCommitsFrom to preview the integration.
    /// A local receiver is snapshotted automatically; untracked files require interactive approval. The checkout is not modified. Export the result with an explicit path to write it to a checkout.
    /// Cherry-picks preserve the source author and author date, use the calling client's Git config for committer identity, and reuse the source committer date for reproducible hashes. When a module or an agent pulls, that identity is used only with the owner's approval, otherwise the commits are attributed to the agent that asked (see withCommit); a fast-forward commits nothing and needs no committer. Origin trailers track cherry-picked commits. Divergent merge commits require manual integration.
    ///
    /// # Arguments
    ///
    /// * `source` - Git-backed source workspace. For a local checkout, call snapshot on the source first and pass the returned workspace.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_commits_from_opts<'a>(
        &self,
        source: impl IntoID<Id>,
        opts: WorkspaceWithCommitsFromOpts<'a>,
    ) -> Workspace {
        let mut query = self.selection.select("withCommitsFrom");
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(commits) = opts.commits {
            query = query.arg("commits", commits);
        }
        if let Some(max_commits) = opts.max_commits {
            query = query.arg("maxCommits", max_commits);
        }
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Create a Git commit from a changeset and return a stable workspace with HEAD advanced.
    /// The changeset is three-way merged into both HEAD and the frozen working tree. Compatible unselected edits remain uncommitted; incoming changes need not already be in the working tree. Conflicts with either tree fail without modifying the workspace. Empty changesets, or changes already present in HEAD, fail with nothing to commit.
    /// A local workspace is snapshotted automatically before committing; untracked files require interactive approval. The host checkout is not modified.
    /// Missing author fields are resolved from Git config in the calling client's working directory at commit time, then recorded explicitly for reproducible commits. Unconfigured fields default to Dagger and dagger@localhost. When a module or an agent commits, that identity is used only with the owner's approval; if it is denied or cannot be asked, the commit is attributed to the agent that asked, as <agent>@<trace ID> named for the agent (for a module without an agent, the module's name; otherwise dagger), or as Dagger <dagger@localhost> outside a trace.
    ///
    /// # Arguments
    ///
    /// * `changes` - Changeset to commit, for example git.uncommitted.filter(...). Paths are rooted at the repository; rename sides are determined by the changeset. Git metadata (.git) is ignored; metadata-only changes fail with nothing to commit.
    /// * `message` - Commit message.
    /// * `date` - RFC3339 author and committer date. Required for reproducible commits.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_commit(
        &self,
        changes: impl IntoID<Id>,
        message: impl Into<String>,
        date: impl Into<String>,
    ) -> Workspace {
        let mut query = self.selection.select("withCommit");
        query = query.arg_lazy(
            "changes",
            Box::new(move || {
                let changes = changes.clone();
                Box::pin(async move { changes.into_id().await.unwrap().quote() })
            }),
        );
        query = query.arg("message", message.into());
        query = query.arg("date", date.into());
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Create a Git commit from a changeset and return a stable workspace with HEAD advanced.
    /// The changeset is three-way merged into both HEAD and the frozen working tree. Compatible unselected edits remain uncommitted; incoming changes need not already be in the working tree. Conflicts with either tree fail without modifying the workspace. Empty changesets, or changes already present in HEAD, fail with nothing to commit.
    /// A local workspace is snapshotted automatically before committing; untracked files require interactive approval. The host checkout is not modified.
    /// Missing author fields are resolved from Git config in the calling client's working directory at commit time, then recorded explicitly for reproducible commits. Unconfigured fields default to Dagger and dagger@localhost. When a module or an agent commits, that identity is used only with the owner's approval; if it is denied or cannot be asked, the commit is attributed to the agent that asked, as <agent>@<trace ID> named for the agent (for a module without an agent, the module's name; otherwise dagger), or as Dagger <dagger@localhost> outside a trace.
    ///
    /// # Arguments
    ///
    /// * `changes` - Changeset to commit, for example git.uncommitted.filter(...). Paths are rooted at the repository; rename sides are determined by the changeset. Git metadata (.git) is ignored; metadata-only changes fail with nothing to commit.
    /// * `message` - Commit message.
    /// * `date` - RFC3339 author and committer date. Required for reproducible commits.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_commit_opts<'a>(
        &self,
        changes: impl IntoID<Id>,
        message: impl Into<String>,
        date: impl Into<String>,
        opts: WorkspaceWithCommitOpts<'a>,
    ) -> Workspace {
        let mut query = self.selection.select("withCommit");
        query = query.arg_lazy(
            "changes",
            Box::new(move || {
                let changes = changes.clone();
                Box::pin(async move { changes.into_id().await.unwrap().quote() })
            }),
        );
        query = query.arg("message", message.into());
        query = query.arg("date", date.into());
        if let Some(author_name) = opts.author_name {
            query = query.arg("authorName", author_name);
        }
        if let Some(author_email) = opts.author_email {
            query = query.arg("authorEmail", author_email);
        }
        if let Some(signoff) = opts.signoff {
            query = query.arg("signoff", signoff);
        }
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Move this workspace's Git HEAD to a commit and return the resulting stable workspace.
    /// A local workspace is snapshotted automatically before resetting; untracked files require interactive approval. The host checkout is not modified. By default the difference between the previous working tree and the target commit stays uncommitted, as with git reset --mixed, so history can be reworked and reapplied with withCommit — e.g. to amend the latest commit message, reset to its parent and commit again.
    /// With hard, the working tree is reset to the commit and every uncommitted change is discarded.
    /// Commits orphaned by the reset are not preserved: the frozen repository keeps reachable history only, so a reset cannot be undone by resetting forward again.
    ///
    /// # Arguments
    ///
    /// * `commit` - Commit to reset HEAD to, resolved against this workspace's repository like GitRepository.ref: a full commit hash, an unambiguous hex prefix (4-40 characters), or a ref name, optionally followed by revision suffixes such as HEAD~1, main^2 or abc1234~2. Only the commit it resolves to is used: a ref name selects its commit, it does not check out that ref.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_reset(&self, commit: impl Into<String>) -> Workspace {
        let mut query = self.selection.select("withReset");
        query = query.arg("commit", commit.into());
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Move this workspace's Git HEAD to a commit and return the resulting stable workspace.
    /// A local workspace is snapshotted automatically before resetting; untracked files require interactive approval. The host checkout is not modified. By default the difference between the previous working tree and the target commit stays uncommitted, as with git reset --mixed, so history can be reworked and reapplied with withCommit — e.g. to amend the latest commit message, reset to its parent and commit again.
    /// With hard, the working tree is reset to the commit and every uncommitted change is discarded.
    /// Commits orphaned by the reset are not preserved: the frozen repository keeps reachable history only, so a reset cannot be undone by resetting forward again.
    ///
    /// # Arguments
    ///
    /// * `commit` - Commit to reset HEAD to, resolved against this workspace's repository like GitRepository.ref: a full commit hash, an unambiguous hex prefix (4-40 characters), or a ref name, optionally followed by revision suffixes such as HEAD~1, main^2 or abc1234~2. Only the commit it resolves to is used: a ref name selects its commit, it does not check out that ref.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_reset_opts(
        &self,
        commit: impl Into<String>,
        opts: WorkspaceWithResetOpts,
    ) -> Workspace {
        let mut query = self.selection.select("withReset");
        query = query.arg("commit", commit.into());
        if let Some(hard) = opts.hard {
            query = query.arg("hard", hard);
        }
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a snapshot of this workspace as a stable value.
    /// Git capture is a progressive enhancement: if the workspace has no Git repository or commits, or the client cannot capture Git, return this workspace unchanged. Approval rejections and capture failures remain errors.
    /// Use the returned workspace for subsequent reads, edits, and module loading against the captured baseline. Snapshotting an existing stable value preserves its baseline; snapshot currentWorkspace again to capture later checkout changes.
    /// Only the owning client can capture a local checkout. Tracked changes are captured automatically; untracked files require interactive approval. Remote Git refs are pinned to their resolved commits. Capturing leaves the checkout unchanged.
    /// The recipe is portable when a remote can serve its base; otherwise it is frozen for this session only.
    pub fn snapshot(&self) -> Workspace {
        let query = self.selection.select("snapshot");
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Select workspace-root-relative config and lockfile paths. Empty paths clear the selection.
    ///
    /// # Arguments
    ///
    /// * `config_file` - Config file path.
    /// * `lock_file` - Lockfile path.
    pub fn with_config_paths(
        &self,
        config_file: impl Into<String>,
        lock_file: impl Into<String>,
    ) -> Workspace {
        let mut query = self.selection.select("withConfigPaths");
        query = query.arg("configFile", config_file.into());
        query = query.arg("lockFile", lock_file.into());
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Select the config environment carried by this workspace.
    ///
    /// # Arguments
    ///
    /// * `name` - Environment name, or empty to clear the selection.
    pub fn with_config_environment(&self, name: impl Into<String>) -> Workspace {
        let mut query = self.selection.select("withConfigEnvironment");
        query = query.arg("name", name.into());
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with the calling client's user-level config re-read and applied.
    /// User-level config (the [workspaces.*] section of the Dagger config file) is read when a session loads its workspace, and snapshots keep that configuration. Call this to pick up edits made since, for example when an agent reloads its modules.
    /// The entry is matched by the workspace's git origin remote. A workspace without one, or without a matching entry, gets no user-level config.
    pub fn with_user_config(&self) -> Workspace {
        let query = self.selection.select("withUserConfig");
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Selected native workspace config file relative to the workspace cwd, if any.
    pub async fn config_file(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("configFile");
        query.execute(self.graphql_client.clone()).await
    }
    /// Returns a Directory from the workspace.
    /// Relative paths resolve from the workspace cwd. Absolute paths resolve from the workspace root.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the directory to retrieve. Relative paths (e.g., "src") resolve from the workspace cwd; absolute paths (e.g., "/src") resolve from the workspace root.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn directory(&self, path: impl Into<String>) -> Directory {
        let mut query = self.selection.select("directory");
        query = query.arg("path", path.into());
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns a Directory from the workspace.
    /// Relative paths resolve from the workspace cwd. Absolute paths resolve from the workspace root.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the directory to retrieve. Relative paths (e.g., "src") resolve from the workspace cwd; absolute paths (e.g., "/src") resolve from the workspace root.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn directory_opts<'a>(
        &self,
        path: impl Into<String>,
        opts: WorkspaceDirectoryOpts<'a>,
    ) -> Directory {
        let mut query = self.selection.select("directory");
        query = query.arg("path", path.into());
        if let Some(exclude) = opts.exclude {
            query = query.arg("exclude", exclude);
        }
        if let Some(include) = opts.include {
            query = query.arg("include", include);
        }
        if let Some(gitignore) = opts.gitignore {
            query = query.arg("gitignore", gitignore);
        }
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns a File from the workspace.
    /// Relative paths resolve from the workspace cwd. Absolute paths resolve from the workspace root.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the file to retrieve. Relative paths (e.g., "go.mod") resolve from the workspace cwd; absolute paths (e.g., "/go.mod") resolve from the workspace root.
    pub fn file(&self, path: impl Into<String>) -> File {
        let mut query = self.selection.select("file");
        query = query.arg("path", path.into());
        File {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Returns a list of files and directories that match the given pattern.
    /// Patterns match paths relative to the workspace root.
    ///
    /// # Arguments
    ///
    /// * `pattern` - Pattern to match (e.g., "*.md").
    pub async fn glob(&self, pattern: impl Into<String>) -> Result<Vec<String>, DaggerError> {
        let mut query = self.selection.select("glob");
        query = query.arg("pattern", pattern.into());
        query.execute(self.graphql_client.clone()).await
    }
    /// Searches for content matching the given regular expression or literal string.
    /// Uses Rust regex syntax; escape literal ., [, ], {, }, | with backslashes.
    /// Runs ripgrep on the client host, falling back to grep if unavailable.
    ///
    /// # Arguments
    ///
    /// * `pattern` - The text to match.
    ///
    /// A pattern matching too much fails the search: more than 2000 results without a limit, or results over about 8 MiB with or without one (see limit).
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn search(
        &self,
        pattern: impl Into<String>,
    ) -> Result<Vec<SearchResult>, DaggerError> {
        let mut query = self.selection.select("search");
        query = query.arg("pattern", pattern.into());
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| SearchResult {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("SearchResult"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Searches for content matching the given regular expression or literal string.
    /// Uses Rust regex syntax; escape literal ., [, ], {, }, | with backslashes.
    /// Runs ripgrep on the client host, falling back to grep if unavailable.
    ///
    /// # Arguments
    ///
    /// * `pattern` - The text to match.
    ///
    /// A pattern matching too much fails the search: more than 2000 results without a limit, or results over about 8 MiB with or without one (see limit).
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn search_opts<'a>(
        &self,
        pattern: impl Into<String>,
        opts: WorkspaceSearchOpts<'a>,
    ) -> Result<Vec<SearchResult>, DaggerError> {
        let mut query = self.selection.select("search");
        query = query.arg("pattern", pattern.into());
        if let Some(paths) = opts.paths {
            query = query.arg("paths", paths);
        }
        if let Some(globs) = opts.globs {
            query = query.arg("globs", globs);
        }
        if let Some(literal) = opts.literal {
            query = query.arg("literal", literal);
        }
        if let Some(multiline) = opts.multiline {
            query = query.arg("multiline", multiline);
        }
        if let Some(dotall) = opts.dotall {
            query = query.arg("dotall", dotall);
        }
        if let Some(insensitive) = opts.insensitive {
            query = query.arg("insensitive", insensitive);
        }
        if let Some(skip_ignored) = opts.skip_ignored {
            query = query.arg("skipIgnored", skip_ignored);
        }
        if let Some(skip_hidden) = opts.skip_hidden {
            query = query.arg("skipHidden", skip_hidden);
        }
        if let Some(files_only) = opts.files_only {
            query = query.arg("filesOnly", files_only);
        }
        if let Some(limit) = opts.limit {
            query = query.arg("limit", limit);
        }
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| SearchResult {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("SearchResult"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Search for a file or directory by walking up from the start path within the workspace.
    /// Returns the absolute workspace path if found, or null if not found.
    /// Relative start paths resolve from the workspace cwd.
    /// The search stops at the workspace root and will not traverse above it.
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the file or directory to search for.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn find_up(&self, name: impl Into<String>) -> Result<String, DaggerError> {
        let mut query = self.selection.select("findUp");
        query = query.arg("name", name.into());
        query.execute(self.graphql_client.clone()).await
    }
    /// Search for a file or directory by walking up from the start path within the workspace.
    /// Returns the absolute workspace path if found, or null if not found.
    /// Relative start paths resolve from the workspace cwd.
    /// The search stops at the workspace root and will not traverse above it.
    ///
    /// # Arguments
    ///
    /// * `name` - The name of the file or directory to search for.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn find_up_opts<'a>(
        &self,
        name: impl Into<String>,
        opts: WorkspaceFindUpOpts<'a>,
    ) -> Result<String, DaggerError> {
        let mut query = self.selection.select("findUp");
        query = query.arg("name", name.into());
        if let Some(from) = opts.from {
            query = query.arg("from", from);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// Find project roots marked by any of the given filenames, starting from a path relative to the workspace cwd.
    /// Returns cwd-relative directory paths for every marked directory at or below start, plus the nearest marked ancestor when start itself is not marked.
    /// Each returned path is usable as-is with other workspace APIs, e.g. directory(path).
    ///
    /// # Arguments
    ///
    /// * `markers` - File basenames that mark a project root (e.g. ["go.mod"] or ["deno.json", "deno.jsonc"]).
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn find_roots(
        &self,
        markers: Vec<impl Into<String>>,
    ) -> Result<Vec<String>, DaggerError> {
        let mut query = self.selection.select("findRoots");
        query = query.arg(
            "markers",
            markers
                .into_iter()
                .map(|i| i.into())
                .collect::<Vec<String>>(),
        );
        query.execute(self.graphql_client.clone()).await
    }
    /// Find project roots marked by any of the given filenames, starting from a path relative to the workspace cwd.
    /// Returns cwd-relative directory paths for every marked directory at or below start, plus the nearest marked ancestor when start itself is not marked.
    /// Each returned path is usable as-is with other workspace APIs, e.g. directory(path).
    ///
    /// # Arguments
    ///
    /// * `markers` - File basenames that mark a project root (e.g. ["go.mod"] or ["deno.json", "deno.jsonc"]).
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn find_roots_opts<'a>(
        &self,
        markers: Vec<impl Into<String>>,
        opts: WorkspaceFindRootsOpts<'a>,
    ) -> Result<Vec<String>, DaggerError> {
        let mut query = self.selection.select("findRoots");
        query = query.arg(
            "markers",
            markers
                .into_iter()
                .map(|i| i.into())
                .collect::<Vec<String>>(),
        );
        if let Some(start) = opts.start {
            query = query.arg("start", start);
        }
        if let Some(exclude) = opts.exclude {
            query = query.arg("exclude", exclude);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// Git state for this workspace. Errors if the workspace is not in a git repository.
    pub fn git(&self) -> WorkspaceGit {
        let query = self.selection.select("git");
        WorkspaceGit {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a new or replaced file, without mutating the source.
    ///
    /// # Arguments
    ///
    /// * `path` - Path of the new file. Relative paths resolve from the workspace cwd.
    /// * `contents` - Contents of the new file.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_new_file(&self, path: impl Into<String>, contents: impl Into<String>) -> Workspace {
        let mut query = self.selection.select("withNewFile");
        query = query.arg("path", path.into());
        query = query.arg("contents", contents.into());
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a new or replaced file, without mutating the source.
    ///
    /// # Arguments
    ///
    /// * `path` - Path of the new file. Relative paths resolve from the workspace cwd.
    /// * `contents` - Contents of the new file.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_new_file_opts(
        &self,
        path: impl Into<String>,
        contents: impl Into<String>,
        opts: WorkspaceWithNewFileOpts,
    ) -> Workspace {
        let mut query = self.selection.select("withNewFile");
        query = query.arg("path", path.into());
        query = query.arg("contents", contents.into());
        if let Some(permissions) = opts.permissions {
            query = query.arg("permissions", permissions);
        }
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a file added or replaced, without mutating the source.
    ///
    /// # Arguments
    ///
    /// * `path` - Destination path. Relative paths resolve from the workspace cwd.
    /// * `source` - File to add.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_file(&self, path: impl Into<String>, source: impl IntoID<Id>) -> Workspace {
        let mut query = self.selection.select("withFile");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a file added or replaced, without mutating the source.
    ///
    /// # Arguments
    ///
    /// * `path` - Destination path. Relative paths resolve from the workspace cwd.
    /// * `source` - File to add.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_file_opts(
        &self,
        path: impl Into<String>,
        source: impl IntoID<Id>,
        opts: WorkspaceWithFileOpts,
    ) -> Workspace {
        let mut query = self.selection.select("withFile");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(permissions) = opts.permissions {
            query = query.arg("permissions", permissions);
        }
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with the given path replaced by a directory, without mutating the source.
    /// The source becomes the entire contents of the path: anything already there that the source does not carry is removed. Use withDirectory to keep it instead.
    ///
    /// # Arguments
    ///
    /// * `path` - Path to replace. Relative paths resolve from the workspace cwd.
    /// * `source` - Directory to write there.
    pub fn with_new_directory(
        &self,
        path: impl Into<String>,
        source: impl IntoID<Id>,
    ) -> Workspace {
        let mut query = self.selection.select("withNewDirectory");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a directory merged into the given path, without mutating the source.
    /// Anything already at the path stays, and files the source carries win, as with Directory.withDirectory. Use withNewDirectory to replace the path instead.
    ///
    /// # Arguments
    ///
    /// * `path` - Path to merge into. Relative paths resolve from the workspace cwd.
    /// * `source` - Directory to merge there.
    pub fn with_directory(&self, path: impl Into<String>, source: impl IntoID<Id>) -> Workspace {
        let mut query = self.selection.select("withDirectory");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a file removed, without mutating the source.
    ///
    /// # Arguments
    ///
    /// * `path` - Path of the file to remove. Relative paths resolve from the workspace cwd.
    pub fn without_file(&self, path: impl Into<String>) -> Workspace {
        let mut query = self.selection.select("withoutFile");
        query = query.arg("path", path.into());
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with files removed, without mutating the source.
    ///
    /// # Arguments
    ///
    /// * `paths` - Paths of the files to remove. Relative paths resolve from the workspace cwd.
    pub fn without_files(&self, paths: Vec<impl Into<String>>) -> Workspace {
        let mut query = self.selection.select("withoutFiles");
        query = query.arg(
            "paths",
            paths.into_iter().map(|i| i.into()).collect::<Vec<String>>(),
        );
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a directory removed, without mutating the source.
    ///
    /// # Arguments
    ///
    /// * `path` - Path of the directory to remove. Relative paths resolve from the workspace cwd.
    pub fn without_directory(&self, path: impl Into<String>) -> Workspace {
        let mut query = self.selection.select("withoutDirectory");
        query = query.arg("path", path.into());
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a changeset applied, without mutating the source.
    ///
    /// # Arguments
    ///
    /// * `changes` - Changes to apply.
    pub fn with_changes(&self, changes: impl IntoID<Id>) -> Workspace {
        let mut query = self.selection.select("withChanges");
        query = query.arg_lazy(
            "changes",
            Box::new(move || {
                let changes = changes.clone();
                Box::pin(async move { changes.into_id().await.unwrap().quote() })
            }),
        );
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with the given Git-compatible patch file applied, without mutating the source.
    /// Paths in the patch are relative to the workspace root, whatever its cwd, as `git diff` writes them. Sections for paths in a mount apply to the mounted content; a section cannot move a file across a mount boundary or delete a mount point.
    ///
    /// # Arguments
    ///
    /// * `patch` - File containing the patch to apply
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_patch_file(&self, patch: impl IntoID<Id>) -> Workspace {
        let mut query = self.selection.select("withPatchFile");
        query = query.arg_lazy(
            "patch",
            Box::new(move || {
                let patch = patch.clone();
                Box::pin(async move { patch.into_id().await.unwrap().quote() })
            }),
        );
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with the given Git-compatible patch file applied, without mutating the source.
    /// Paths in the patch are relative to the workspace root, whatever its cwd, as `git diff` writes them. Sections for paths in a mount apply to the mounted content; a section cannot move a file across a mount boundary or delete a mount point.
    ///
    /// # Arguments
    ///
    /// * `patch` - File containing the patch to apply
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_patch_file_opts(
        &self,
        patch: impl IntoID<Id>,
        opts: WorkspaceWithPatchFileOpts,
    ) -> Workspace {
        let mut query = self.selection.select("withPatchFile");
        query = query.arg_lazy(
            "patch",
            Box::new(move || {
                let patch = patch.clone();
                Box::pin(async move { patch.into_id().await.unwrap().quote() })
            }),
        );
        if let Some(on_conflict) = opts.on_conflict {
            query = query.arg("onConflict", on_conflict);
        }
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with its working directory pointed at the given workspace-relative path.
    ///
    /// # Arguments
    ///
    /// * `path` - Workspace-relative path to use as the working directory.
    pub fn with_workdir(&self, path: impl Into<String>) -> Workspace {
        let mut query = self.selection.select("withWorkdir");
        query = query.arg("path", path.into());
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a directory mounted at the given path, without mutating the source.
    /// Mounted content is readable and editable through the normal workspace file tools but shadows the source at the mount path and stays out of the pending changeset: neither it nor edits to it appear in changes or are exported. Use withoutMount to remove the mount.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the mounted directory. Relative paths resolve from the workspace cwd.
    /// * `source` - Directory to mount.
    pub fn with_mounted_directory(
        &self,
        path: impl Into<String>,
        source: impl IntoID<Id>,
    ) -> Workspace {
        let mut query = self.selection.select("withMountedDirectory");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a file mounted at the given path, without mutating the source.
    /// Mounted content is readable and editable through the normal workspace file tools but shadows the source at the mount path and stays out of the pending changeset: neither it nor edits to it appear in changes or are exported. Use withoutMount to remove the mount.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the mounted file. Relative paths resolve from the workspace cwd.
    /// * `source` - File to mount.
    pub fn with_mounted_file(&self, path: impl Into<String>, source: impl IntoID<Id>) -> Workspace {
        let mut query = self.selection.select("withMountedFile");
        query = query.arg("path", path.into());
        query = query.arg_lazy(
            "source",
            Box::new(move || {
                let source = source.clone();
                Box::pin(async move { source.into_id().await.unwrap().quote() })
            }),
        );
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with the content mounted at the given path unmounted.
    /// Removes directory and file mounts at or below the path, revealing the underlying workspace content. Other mounts and pending changes are preserved.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the mount to remove. Relative paths resolve from the workspace cwd. Use / to remove all mounts.
    pub fn without_mount(&self, path: impl Into<String>) -> Workspace {
        let mut query = self.selection.select("withoutMount");
        query = query.arg("path", path.into());
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a module installed in its config.
    /// When the session selects an env, the module is recorded in that env's overlay and the env is created if missing.
    ///
    /// # Arguments
    ///
    /// * `r#ref` - Module reference to install.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_module(&self, r#ref: impl Into<String>) -> Workspace {
        let mut query = self.selection.select("withModule");
        query = query.arg("ref", r#ref.into());
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a module installed in its config.
    /// When the session selects an env, the module is recorded in that env's overlay and the env is created if missing.
    ///
    /// # Arguments
    ///
    /// * `r#ref` - Module reference to install.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_module_opts<'a>(
        &self,
        r#ref: impl Into<String>,
        opts: WorkspaceWithModuleOpts<'a>,
    ) -> Workspace {
        let mut query = self.selection.select("withModule");
        query = query.arg("ref", r#ref.into());
        if let Some(name) = opts.name {
            query = query.arg("name", name);
        }
        if let Some(here) = opts.here {
            query = query.arg("here", here);
        }
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a module removed from its config.
    /// When the session selects an env, only that env's overlay entry is removed.
    ///
    /// # Arguments
    ///
    /// * `name` - Installed module name or source to remove. Version selectors are not accepted.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn without_module(&self, name: impl Into<String>) -> Workspace {
        let mut query = self.selection.select("withoutModule");
        query = query.arg("name", name.into());
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a module removed from its config.
    /// When the session selects an env, only that env's overlay entry is removed.
    ///
    /// # Arguments
    ///
    /// * `name` - Installed module name or source to remove. Version selectors are not accepted.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn without_module_opts(
        &self,
        name: impl Into<String>,
        opts: WorkspaceWithoutModuleOpts,
    ) -> Workspace {
        let mut query = self.selection.select("withoutModule");
        query = query.arg("name", name.into());
        if let Some(here) = opts.here {
            query = query.arg("here", here);
        }
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with an SDK installed in its config.
    ///
    /// # Arguments
    ///
    /// * `r#ref` - SDK module reference to install.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_sdk(&self, r#ref: impl Into<String>) -> Workspace {
        let mut query = self.selection.select("withSdk");
        query = query.arg("ref", r#ref.into());
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with an SDK installed in its config.
    ///
    /// # Arguments
    ///
    /// * `r#ref` - SDK module reference to install.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_sdk_opts<'a>(
        &self,
        r#ref: impl Into<String>,
        opts: WorkspaceWithSdkOpts<'a>,
    ) -> Workspace {
        let mut query = self.selection.select("withSdk");
        query = query.arg("ref", r#ref.into());
        if let Some(name) = opts.name {
            query = query.arg("name", name);
        }
        if let Some(here) = opts.here {
            query = query.arg("here", here);
        }
        if let Some(as_sdk_name) = opts.as_sdk_name {
            query = query.arg("asSdkName", as_sdk_name);
        }
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with an SDK removed from its config.
    ///
    /// # Arguments
    ///
    /// * `name` - Name of the installed SDK entry to remove.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn without_sdk(&self, name: impl Into<String>) -> Workspace {
        let mut query = self.selection.select("withoutSdk");
        query = query.arg("name", name.into());
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with an SDK removed from its config.
    ///
    /// # Arguments
    ///
    /// * `name` - Name of the installed SDK entry to remove.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn without_sdk_opts(
        &self,
        name: impl Into<String>,
        opts: WorkspaceWithoutSdkOpts,
    ) -> Workspace {
        let mut query = self.selection.select("withoutSdk");
        query = query.arg("name", name.into());
        if let Some(here) = opts.here {
            query = query.arg("here", here);
        }
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with an installed module selected as its main.
    /// Every other main selection is cleared. The main module lives in the base workspace config.
    ///
    /// # Arguments
    ///
    /// * `name` - Exact installed module name.
    pub fn with_main(&self, name: impl Into<String>) -> Workspace {
        let mut query = self.selection.select("withMain");
        query = query.arg("name", name.into());
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Compatibility alias for withMain.
    ///
    /// # Arguments
    ///
    /// * `name` - Exact installed module name.
    pub fn with_entrypoint(&self, name: impl Into<String>) -> Workspace {
        let mut query = self.selection.select("withEntrypoint");
        query = query.arg("name", name.into());
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with no module selected as its main.
    pub fn without_main(&self) -> Workspace {
        let query = self.selection.select("withoutMain");
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Compatibility alias for withoutMain.
    pub fn without_entrypoint(&self) -> Workspace {
        let query = self.selection.select("withoutEntrypoint");
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a location initialized as a module scope.
    /// The selected SDK module records the scope and generates the module source.
    ///
    /// # Arguments
    ///
    /// * `sdk` - Workspace SDK name or module entry name to use. Required.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_init_module(&self, sdk: impl Into<String>) -> Workspace {
        let mut query = self.selection.select("withInitModule");
        query = query.arg("sdk", sdk.into());
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a location initialized as a module scope.
    /// The selected SDK module records the scope and generates the module source.
    ///
    /// # Arguments
    ///
    /// * `sdk` - Workspace SDK name or module entry name to use. Required.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_init_module_opts<'a>(
        &self,
        sdk: impl Into<String>,
        opts: WorkspaceWithInitModuleOpts<'a>,
    ) -> Workspace {
        let mut query = self.selection.select("withInitModule");
        query = query.arg("sdk", sdk.into());
        if let Some(name) = opts.name {
            query = query.arg("name", name);
        }
        if let Some(path) = opts.path {
            query = query.arg("path", path);
        }
        if let Some(install) = opts.install {
            query = query.arg("install", install);
        }
        if let Some(main) = opts.main {
            query = query.arg("main", main);
        }
        if let Some(entrypoint) = opts.entrypoint {
            query = query.arg("entrypoint", entrypoint);
        }
        if let Some(settings) = opts.settings {
            query = query.arg("settings", settings);
        }
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return the selected SDK module's current scope at this workspace location.
    ///
    /// # Arguments
    ///
    /// * `sdk` - SDK name to probe. Required.
    pub async fn detect_scope(&self, sdk: impl Into<String>) -> Result<String, DaggerError> {
        let mut query = self.selection.select("detectScope");
        query = query.arg("sdk", sdk.into());
        query.execute(self.graphql_client.clone()).await
    }
    /// Return this workspace with a generated module client added to one SDK scope.
    /// Select the deepest detected or registered scope. Fail if several SDKs have that deepest scope.
    ///
    /// # Arguments
    ///
    /// * `module` - Explicit local path or module address to generate a client for. Installed module names are not supported.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_client(&self, module: impl Into<String>) -> Workspace {
        let mut query = self.selection.select("withClient");
        query = query.arg("module", module.into());
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a generated module client added to one SDK scope.
    /// Select the deepest detected or registered scope. Fail if several SDKs have that deepest scope.
    ///
    /// # Arguments
    ///
    /// * `module` - Explicit local path or module address to generate a client for. Installed module names are not supported.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_client_opts<'a>(
        &self,
        module: impl Into<String>,
        opts: WorkspaceWithClientOpts<'a>,
    ) -> Workspace {
        let mut query = self.selection.select("withClient");
        query = query.arg("module", module.into());
        if let Some(sdk) = opts.sdk {
            query = query.arg("sdk", sdk);
        }
        if let Some(settings) = opts.settings {
            query = query.arg("settings", settings);
        }
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a module client removed from the deepest matching recorded scope.
    /// Fail if several SDKs have that deepest scope. The selected SDK module regenerates the complete scope.
    /// If invalid client targets remain, save the removal and skip generation until those targets are corrected or removed.
    ///
    /// # Arguments
    ///
    /// * `module` - The recorded target to remove.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn without_client(&self, module: impl Into<String>) -> Workspace {
        let mut query = self.selection.select("withoutClient");
        query = query.arg("module", module.into());
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a module client removed from the deepest matching recorded scope.
    /// Fail if several SDKs have that deepest scope. The selected SDK module regenerates the complete scope.
    /// If invalid client targets remain, save the removal and skip generation until those targets are corrected or removed.
    ///
    /// # Arguments
    ///
    /// * `module` - The recorded target to remove.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn without_client_opts<'a>(
        &self,
        module: impl Into<String>,
        opts: WorkspaceWithoutClientOpts<'a>,
    ) -> Workspace {
        let mut query = self.selection.select("withoutClient");
        query = query.arg("module", module.into());
        if let Some(sdk) = opts.sdk {
            query = query.arg("sdk", sdk);
        }
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with the selected module clients updated.
    /// The engine re-reads the source of each selected client target and writes the lock entries that those targets reach.
    /// The selected SDK module then regenerates every scope that owns one of the targets.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_updated_clients(&self) -> Workspace {
        let query = self.selection.select("withUpdatedClients");
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with the selected module clients updated.
    /// The engine re-reads the source of each selected client target and writes the lock entries that those targets reach.
    /// The selected SDK module then regenerates every scope that owns one of the targets.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_updated_clients_opts<'a>(
        &self,
        opts: WorkspaceWithUpdatedClientsOpts<'a>,
    ) -> Workspace {
        let mut query = self.selection.select("withUpdatedClients");
        if let Some(modules) = opts.modules {
            query = query.arg("modules", modules);
        }
        if let Some(all) = opts.all {
            query = query.arg("all", all);
        }
        if let Some(sdk) = opts.sdk {
            query = query.arg("sdk", sdk);
        }
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a configuration value written.
    /// When the session selects an env, the key is scoped to that env's overlay and the env is created if missing.
    ///
    /// # Arguments
    ///
    /// * `key` - Dotted key path.
    /// * `value` - Value to set. Bools, integers, and comma-separated arrays are auto-detected.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_config_value(&self, key: impl Into<String>, value: impl Into<String>) -> Workspace {
        let mut query = self.selection.select("withConfigValue");
        query = query.arg("key", key.into());
        query = query.arg("value", value.into());
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a configuration value written.
    /// When the session selects an env, the key is scoped to that env's overlay and the env is created if missing.
    ///
    /// # Arguments
    ///
    /// * `key` - Dotted key path.
    /// * `value` - Value to set. Bools, integers, and comma-separated arrays are auto-detected.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_config_value_opts<'a>(
        &self,
        key: impl Into<String>,
        value: impl Into<String>,
        opts: WorkspaceWithConfigValueOpts<'a>,
    ) -> Workspace {
        let mut query = self.selection.select("withConfigValue");
        query = query.arg("key", key.into());
        query = query.arg("value", value.into());
        if let Some(values) = opts.values {
            query = query.arg("values", values);
        }
        if let Some(here) = opts.here {
            query = query.arg("here", here);
        }
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a configuration value removed.
    /// Errors when the key is not currently set.
    /// When the session selects an env, the key is scoped to that env's overlay.
    ///
    /// # Arguments
    ///
    /// * `key` - Dotted key path (e.g. modules.greeter.settings.greeting).
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn without_config_value(&self, key: impl Into<String>) -> Workspace {
        let mut query = self.selection.select("withoutConfigValue");
        query = query.arg("key", key.into());
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a configuration value removed.
    /// Errors when the key is not currently set.
    /// When the session selects an env, the key is scoped to that env's overlay.
    ///
    /// # Arguments
    ///
    /// * `key` - Dotted key path (e.g. modules.greeter.settings.greeting).
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn without_config_value_opts(
        &self,
        key: impl Into<String>,
        opts: WorkspaceWithoutConfigValueOpts,
    ) -> Workspace {
        let mut query = self.selection.select("withoutConfigValue");
        query = query.arg("key", key.into());
        if let Some(here) = opts.here {
            query = query.arg("here", here);
        }
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a named config environment created.
    ///
    /// # Arguments
    ///
    /// * `name` - Environment name.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_config_env(&self, name: impl Into<String>) -> Workspace {
        let mut query = self.selection.select("withConfigEnv");
        query = query.arg("name", name.into());
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a named config environment created.
    ///
    /// # Arguments
    ///
    /// * `name` - Environment name.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_config_env_opts(
        &self,
        name: impl Into<String>,
        opts: WorkspaceWithConfigEnvOpts,
    ) -> Workspace {
        let mut query = self.selection.select("withConfigEnv");
        query = query.arg("name", name.into());
        if let Some(here) = opts.here {
            query = query.arg("here", here);
        }
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a named config environment removed.
    ///
    /// # Arguments
    ///
    /// * `name` - Environment name.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn without_config_env(&self, name: impl Into<String>) -> Workspace {
        let mut query = self.selection.select("withoutConfigEnv");
        query = query.arg("name", name.into());
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with a named config environment removed.
    ///
    /// # Arguments
    ///
    /// * `name` - Environment name.
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn without_config_env_opts(
        &self,
        name: impl Into<String>,
        opts: WorkspaceWithoutConfigEnvOpts,
    ) -> Workspace {
        let mut query = self.selection.select("withoutConfigEnv");
        query = query.arg("name", name.into());
        if let Some(here) = opts.here {
            query = query.arg("here", here);
        }
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with refreshed lockfile state.
    /// SDK client scopes are regenerated unless noGenerate is true.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_updated_lock(&self) -> Workspace {
        let query = self.selection.select("withUpdatedLock");
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with refreshed lockfile state.
    /// SDK client scopes are regenerated unless noGenerate is true.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_updated_lock_opts(&self, opts: WorkspaceWithUpdatedLockOpts) -> Workspace {
        let mut query = self.selection.select("withUpdatedLock");
        if let Some(no_generate) = opts.no_generate {
            query = query.arg("noGenerate", no_generate);
        }
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with updated module sources, versions and lockfile state.
    /// An SDK client scope is regenerated when it targets an updated module.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_updated_modules(&self) -> Workspace {
        let query = self.selection.select("withUpdatedModules");
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace with updated module sources, versions and lockfile state.
    /// An SDK client scope is regenerated when it targets an updated module.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn with_updated_modules_opts<'a>(
        &self,
        opts: WorkspaceWithUpdatedModulesOpts<'a>,
    ) -> Workspace {
        let mut query = self.selection.select("withUpdatedModules");
        if let Some(names) = opts.names {
            query = query.arg("names", names);
        }
        if let Some(version) = opts.version {
            query = query.arg("version", version);
        }
        if let Some(source) = opts.source {
            query = query.arg("source", source);
        }
        Workspace {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Installed SDKs.
    pub async fn sdks(&self) -> Result<Vec<WorkspaceSdk>, DaggerError> {
        let query = self.selection.select("sdks");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| WorkspaceSdk {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("WorkspaceSDK"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// An installed SDK, by name.
    ///
    /// # Arguments
    ///
    /// * `name` - SDK name to look up.
    pub fn sdk(&self, name: impl Into<String>) -> WorkspaceSdk {
        let mut query = self.selection.select("sdk");
        query = query.arg("name", name.into());
        WorkspaceSdk {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace's changes, with paths relative to its working directory.
    /// Pass from to compare against an earlier workspace state. Omitting it preserves the cumulative behavior used by clients from before this argument was added.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn changes(&self) -> Changeset {
        let query = self.selection.select("changes");
        Changeset {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return this workspace's changes, with paths relative to its working directory.
    /// Pass from to compare against an earlier workspace state. Omitting it preserves the cumulative behavior used by clients from before this argument was added.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn changes_opts(&self, opts: WorkspaceChangesOpts) -> Changeset {
        let mut query = self.selection.select("changes");
        if let Some(from) = opts.from {
            query = query.arg("from", from);
        }
        Changeset {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Write this workspace's commits and pending changes to a checkout on the calling client.
    /// Path selects the destination; omitting it uses the calling client's current local workspace root, including when exporting a snapshot or committed workspace. Exported file paths are relative to the workspace root regardless of its working directory. This writes only to the client making the call, never the source's client.
    /// A live workspace exported to its own checkout applies only its overlay edits, without capturing the whole checkout. This also applies with an explicit path. Pass from with the same live base to apply only changes since that overlay state.
    /// Other exports integrate divergent commits by cherry-picking, preserve unrelated checkout edits, and refuse conflicts. Live inputs are snapshotted automatically; capturing untracked source files requires interactive approval. Stable inputs retain their baseline. Pass from to save only work since an earlier source value, including previously saved pending edits that are now committed.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn export(&self) -> Result<Void, DaggerError> {
        let query = self.selection.select("export");
        query.execute(self.graphql_client.clone()).await
    }
    /// Write this workspace's commits and pending changes to a checkout on the calling client.
    /// Path selects the destination; omitting it uses the calling client's current local workspace root, including when exporting a snapshot or committed workspace. Exported file paths are relative to the workspace root regardless of its working directory. This writes only to the client making the call, never the source's client.
    /// A live workspace exported to its own checkout applies only its overlay edits, without capturing the whole checkout. This also applies with an explicit path. Pass from with the same live base to apply only changes since that overlay state.
    /// Other exports integrate divergent commits by cherry-picking, preserve unrelated checkout edits, and refuse conflicts. Live inputs are snapshotted automatically; capturing untracked source files requires interactive approval. Stable inputs retain their baseline. Pass from to save only work since an earlier source value, including previously saved pending edits that are now committed.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn export_opts<'a>(
        &self,
        opts: WorkspaceExportOpts<'a>,
    ) -> Result<Void, DaggerError> {
        let mut query = self.selection.select("export");
        if let Some(path) = opts.path {
            query = query.arg("path", path);
        }
        if let Some(from) = opts.from {
            query = query.arg("from", from);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// Read a configuration value from dagger.toml.
    /// If key is empty, returns the full config.
    /// If key points to a scalar, returns the value.
    /// If key points to a table, returns flattened dotted-key output.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn config_read(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("configRead");
        query.execute(self.graphql_client.clone()).await
    }
    /// Read a configuration value from dagger.toml.
    /// If key is empty, returns the full config.
    /// If key points to a scalar, returns the value.
    /// If key points to a table, returns flattened dotted-key output.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub async fn config_read_opts<'a>(
        &self,
        opts: WorkspaceConfigReadOpts<'a>,
    ) -> Result<String, DaggerError> {
        let mut query = self.selection.select("configRead");
        if let Some(key) = opts.key {
            query = query.arg("key", key);
        }
        if let Some(effective) = opts.effective {
            query = query.arg("effective", effective);
        }
        query.execute(self.graphql_client.clone()).await
    }
    /// Installed name of the module selected as the workspace main, or an empty string when none is selected.
    /// Reflects the selected env's effective view. Fails if several modules are selected.
    pub async fn main(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("main");
        query.execute(self.graphql_client.clone()).await
    }
    /// Compatibility alias for main.
    pub async fn entrypoint(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("entrypoint");
        query.execute(self.graphql_client.clone()).await
    }
    /// List named environments defined in the workspace configuration.
    pub async fn env_list(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("envList");
        query.execute(self.graphql_client.clone()).await
    }
    /// List modules defined in the workspace configuration.
    /// Reflects the selected env's effective view.
    pub async fn modules(&self) -> Result<Vec<WorkspaceModule>, DaggerError> {
        let query = self.selection.select("modules");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| WorkspaceModule {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("WorkspaceModule"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Return a module defined in the workspace configuration.
    /// Reflects the selected env's effective view.
    ///
    /// # Arguments
    ///
    /// * `name` - Module name to inspect.
    pub fn module(&self, name: impl Into<String>) -> WorkspaceModule {
        let mut query = self.selection.select("module");
        query = query.arg("name", name.into());
        WorkspaceModule {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Load a module source from a path within the workspace.
    /// Relative paths (e.g., "foo") resolve from the workspace cwd; absolute paths (e.g., "/foo") resolve from the workspace root.
    /// Fails if the path does not point to an initialized module.
    ///
    /// # Arguments
    ///
    /// * `path` - Location of the module source to load, relative to the workspace cwd or absolute from the workspace root.
    pub fn module_source(&self, path: impl Into<String>) -> ModuleSource {
        let mut query = self.selection.select("moduleSource");
        query = query.arg("path", path.into());
        ModuleSource {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Current location within the workspace root.
    /// The workspace root is returned as "/".
    /// Relative paths in workspace APIs resolve from here.
    pub async fn cwd(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("cwd");
        query.execute(self.graphql_client.clone()).await
    }
    /// Discover static object artifacts from workspace modules without evaluating their values.
    /// Omits the paths that the workspace's check.skip, generate.skip, and up.skip settings skip.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn artifacts(&self) -> Artifacts {
        let query = self.selection.select("artifacts");
        Artifacts {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Discover static object artifacts from workspace modules without evaluating their values.
    /// Omits the paths that the workspace's check.skip, generate.skip, and up.skip settings skip.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn artifacts_opts<'a>(&self, opts: WorkspaceArtifactsOpts<'a>) -> Artifacts {
        let mut query = self.selection.select("artifacts");
        if let Some(include) = opts.include {
            query = query.arg("include", include);
        }
        Artifacts {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Plan the explicit migration needed for the current workspace.
    /// Include installed local modules and their local dependencies. Other module candidates remain unchanged unless selected.
    /// The returned plan has an empty changeset and no steps when no migration is needed.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn migrate(&self) -> WorkspaceMigration {
        let query = self.selection.select("migrate");
        WorkspaceMigration {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Plan the explicit migration needed for the current workspace.
    /// Include installed local modules and their local dependencies. Other module candidates remain unchanged unless selected.
    /// The returned plan has an empty changeset and no steps when no migration is needed.
    ///
    /// # Arguments
    ///
    /// * `opt` - optional argument, see inner type for documentation, use <func>_opts to use
    pub fn migrate_opts<'a>(&self, opts: WorkspaceMigrateOpts<'a>) -> WorkspaceMigration {
        let mut query = self.selection.select("migrate");
        if let Some(modules) = opts.modules {
            query = query.arg("modules", modules);
        }
        WorkspaceMigration {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Canonical Dagger address of the workspace location, or an opaque identity for synthetic workspaces.
    pub async fn address(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("address");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for Workspace {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct WorkspaceCommitPick {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for WorkspaceCommitPick {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for WorkspaceCommitPick {
    fn graphql_type() -> &'static str {
        "WorkspaceCommitPick"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl WorkspaceCommitPick {
    /// A unique identifier for this WorkspaceCommitPick.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The commit in the source workspace.
    pub fn commit(&self) -> GitCommit {
        let query = self.selection.select("commit");
        GitCommit {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Whether this commit can be applied.
    pub async fn status(&self) -> Result<WorkspaceCommitPickStatus, DaggerError> {
        let query = self.selection.select("status");
        query.execute(self.graphql_client.clone()).await
    }
    /// Why the commit conflicts, or NONE.
    pub async fn reason(&self) -> Result<WorkspaceCommitPickReason, DaggerError> {
        let query = self.selection.select("reason");
        query.execute(self.graphql_client.clone()).await
    }
    /// Workspace-root-relative conflicting paths. Empty unless the status is CONFLICT.
    pub async fn conflict_paths(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("conflictPaths");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for WorkspaceCommitPick {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct WorkspaceGit {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for WorkspaceGit {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for WorkspaceGit {
    fn graphql_type() -> &'static str {
        "WorkspaceGit"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl WorkspaceGit {
    /// A unique identifier for this WorkspaceGit.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The checked-out HEAD of this workspace.
    pub fn head(&self) -> GitRef {
        let query = self.selection.select("head");
        GitRef {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Return a self-contained Git metadata directory for this workspace's HEAD, including its full reachable history and an index matching HEAD.
    /// Mount this directory at .git alongside workspace.directory("/") to create a usable checkout. Pending workspace edits remain uncommitted; the original checkout's staging state is not preserved.
    /// This is a snapshot: Git writes to a mounted copy do not update the workspace. The workspace must have a Git repository with a HEAD commit.
    pub fn directory(&self) -> Directory {
        let query = self.selection.select("directory");
        Directory {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Uncommitted changes in this workspace, using the same rules as GitRepository.uncommitted.
    pub fn uncommitted(&self) -> Changeset {
        let query = self.selection.select("uncommitted");
        Changeset {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for WorkspaceGit {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct WorkspaceMigration {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for WorkspaceMigration {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for WorkspaceMigration {
    fn graphql_type() -> &'static str {
        "WorkspaceMigration"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl WorkspaceMigration {
    /// A unique identifier for this WorkspaceMigration.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Filesystem changes for the full migration plan.
    pub fn changes(&self) -> Changeset {
        let query = self.selection.select("changes");
        Changeset {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// Logical migration steps, each identified by a stable code.
    pub async fn steps(&self) -> Result<Vec<WorkspaceMigrationStep>, DaggerError> {
        let query = self.selection.select("steps");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| WorkspaceMigrationStep {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("WorkspaceMigrationStep"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Unselected legacy module directories relative to the workspace root. Candidates can include fixtures.
    pub async fn module_candidates(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("moduleCandidates");
        query.execute(self.graphql_client.clone()).await
    }
    /// Native workspace config path after migration, relative to the workspace root. Empty if no workspace config exists.
    pub async fn config_file(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("configFile");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for WorkspaceMigration {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct WorkspaceMigrationStep {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for WorkspaceMigrationStep {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for WorkspaceMigrationStep {
    fn graphql_type() -> &'static str {
        "WorkspaceMigrationStep"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl WorkspaceMigrationStep {
    /// A unique identifier for this WorkspaceMigrationStep.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Stable code identifying this logical migration step.
    pub async fn code(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("code");
        query.execute(self.graphql_client.clone()).await
    }
    /// Generic summary of this step's purpose and impact.
    pub async fn description(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("description");
        query.execute(self.graphql_client.clone()).await
    }
    /// Non-fatal warnings raised while planning this step.
    pub async fn warnings(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("warnings");
        query.execute(self.graphql_client.clone()).await
    }
    /// Filesystem changes for this step.
    pub fn changes(&self) -> Changeset {
        let query = self.selection.select("changes");
        Changeset {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
}
impl Node for WorkspaceMigrationStep {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct WorkspaceModule {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for WorkspaceModule {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for WorkspaceModule {
    fn graphql_type() -> &'static str {
        "WorkspaceModule"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl WorkspaceModule {
    /// A unique identifier for this WorkspaceModule.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Compatibility alias for main.
    pub async fn entrypoint(&self) -> Result<bool, DaggerError> {
        let query = self.selection.select("entrypoint");
        query.execute(self.graphql_client.clone()).await
    }
    /// List constructor-backed settings for this module.
    pub async fn settings(&self) -> Result<Vec<WorkspaceModuleSetting>, DaggerError> {
        let query = self.selection.select("settings");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| WorkspaceModuleSetting {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("WorkspaceModuleSetting"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// List the functions of this module's main object, in GraphQL field form.
    pub async fn functions(&self) -> Result<Vec<String>, DaggerError> {
        let query = self.selection.select("functions");
        query.execute(self.graphql_client.clone()).await
    }
    /// The module name.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// Whether the module is the workspace main (functions aliased to Query root).
    pub async fn main(&self) -> Result<bool, DaggerError> {
        let query = self.selection.select("main");
        query.execute(self.graphql_client.clone()).await
    }
    /// The module source path.
    pub async fn source(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("source");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for WorkspaceModule {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct WorkspaceModuleSetting {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for WorkspaceModuleSetting {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for WorkspaceModuleSetting {
    fn graphql_type() -> &'static str {
        "WorkspaceModuleSetting"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl WorkspaceModuleSetting {
    /// A unique identifier for this WorkspaceModuleSetting.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// The setting key.
    pub async fn key(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("key");
        query.execute(self.graphql_client.clone()).await
    }
    /// The value stored in workspace config after applying the selected workspace environment, or empty when unset.
    pub async fn value(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("value");
        query.execute(self.graphql_client.clone()).await
    }
    /// The constructor argument description.
    pub async fn description(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("description");
        query.execute(self.graphql_client.clone()).await
    }
    /// The constructor argument's declared default, formatted like value, or empty when the argument has no default.
    pub async fn default_value(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("defaultValue");
        query.execute(self.graphql_client.clone()).await
    }
    /// Whether the setting is a string argument, stored as a TOML string even when the value reads as a number or boolean.
    pub async fn is_string(&self) -> Result<bool, DaggerError> {
        let query = self.selection.select("isString");
        query.execute(self.graphql_client.clone()).await
    }
    /// Whether the setting accepts a list of values.
    pub async fn is_list(&self) -> Result<bool, DaggerError> {
        let query = self.selection.select("isList");
        query.execute(self.graphql_client.clone()).await
    }
    /// Whether the setting is an object type resolved from an address string (Container, Directory, File, Secret, Service, ...), which may be a module reference.
    pub async fn is_object(&self) -> Result<bool, DaggerError> {
        let query = self.selection.select("isObject");
        query.execute(self.graphql_client.clone()).await
    }
}
impl Node for WorkspaceModuleSetting {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Clone)]
pub struct WorkspaceSdk {
    pub proc: Option<Arc<DaggerSessionProc>>,
    pub selection: Selection,
    pub graphql_client: DynGraphQLClient,
}
impl IntoID<Id> for WorkspaceSdk {
    fn into_id(
        self,
    ) -> std::pin::Pin<Box<dyn core::future::Future<Output = Result<Id, DaggerError>> + Send>> {
        Box::pin(async move { self.id().await })
    }
}
impl Loadable for WorkspaceSdk {
    fn graphql_type() -> &'static str {
        "WorkspaceSDK"
    }
    fn from_query(
        proc: Option<Arc<DaggerSessionProc>>,
        selection: Selection,
        graphql_client: DynGraphQLClient,
    ) -> Self {
        Self {
            proc,
            selection,
            graphql_client,
        }
    }
}
impl WorkspaceSdk {
    /// A unique identifier for this WorkspaceSDK.
    pub async fn id(&self) -> Result<Id, DaggerError> {
        let query = self.selection.select("id");
        query.execute(self.graphql_client.clone()).await
    }
    /// Generate the modules and clients managed by this SDK.
    pub fn generate(&self) -> Generator {
        let query = self.selection.select("generate");
        Generator {
            proc: self.proc.clone(),
            selection: query,
            graphql_client: self.graphql_client.clone(),
        }
    }
    /// The value a setting records in this SDK's scope settings, as a native JSON value.
    /// Reads [sdks.<name>.scopes."<scope>".settings] from the workspace config, in the scope whose key resolves to path. The setting key is matched without regard to case.
    /// Null when no scope resolves to path, or the scope records no such setting. Fails when the config is invalid, path escapes the workspace root, key matches several recorded settings, or the value cannot be represented as JSON.
    /// Fails when this SDK is no longer installed in the workspace config, even if Workspace.sdk returned it earlier.
    ///
    /// # Arguments
    ///
    /// * `path` - Scope path, relative to the workspace cwd or absolute from the workspace root.
    /// * `key` - Setting name, matched without regard to case.
    pub async fn scope_setting(
        &self,
        path: impl Into<String>,
        key: impl Into<String>,
    ) -> Result<Option<JsonValue>, DaggerError> {
        let mut query = self.selection.select("scopeSetting");
        query = query.arg("path", path.into());
        query = query.arg("key", key.into());
        let query = query.select("id");
        let id: Option<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(id.map(|id| JsonValue {
            proc: self.proc.clone(),
            selection: query
                .root()
                .select("node")
                .arg("id", &id.0)
                .inline_fragment("JSONValue"),
            graphql_client: self.graphql_client.clone(),
        }))
    }
    /// The user-facing SDK name.
    pub async fn name(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("name");
        query.execute(self.graphql_client.clone()).await
    }
    /// The module reference this SDK was installed from.
    pub async fn r#ref(&self) -> Result<String, DaggerError> {
        let query = self.selection.select("ref");
        query.execute(self.graphql_client.clone()).await
    }
    /// Modules authored with this SDK.
    pub async fn modules(&self) -> Result<Vec<WorkspaceModule>, DaggerError> {
        let query = self.selection.select("modules");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| WorkspaceModule {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("WorkspaceModule"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
    /// Clients generated with this SDK.
    pub async fn clients(&self) -> Result<Vec<WorkspaceModule>, DaggerError> {
        let query = self.selection.select("clients");
        let query = query.select("id");
        let ids: Vec<Id> = query.execute(self.graphql_client.clone()).await?;
        Ok(ids
            .into_iter()
            .map(|id| WorkspaceModule {
                proc: self.proc.clone(),
                selection: crate::querybuilder::query()
                    .select("node")
                    .arg("id", &id.0)
                    .inline_fragment("WorkspaceModule"),
                graphql_client: self.graphql_client.clone(),
            })
            .collect())
    }
}
impl Node for WorkspaceSdk {
    fn id(&self) -> impl core::future::Future<Output = Result<Id, DaggerError>> + Send {
        let query = self.selection.select("id");
        let graphql_client = self.graphql_client.clone();
        async move { query.execute(graphql_client).await }
    }
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum AcronymStyle {
    #[serde(rename = "CAPITALIZED")]
    Capitalized,
    #[serde(rename = "UPPERCASE")]
    Uppercase,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum AgentMessageDelivery {
    #[serde(rename = "QUEUED")]
    Queued,
    #[serde(rename = "STARTED")]
    Started,
    #[serde(rename = "STEERED")]
    Steered,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum AgentState {
    #[serde(rename = "FAILED")]
    Failed,
    #[serde(rename = "IDLE")]
    Idle,
    #[serde(rename = "PAUSED")]
    Paused,
    #[serde(rename = "RUNNING")]
    Running,
    #[serde(rename = "STOPPED")]
    Stopped,
    #[serde(rename = "WAITING_INPUT")]
    WaitingInput,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum ArtifactDimensionKind {
    #[serde(rename = "COLLECTION")]
    Collection,
    #[serde(rename = "MODULE")]
    Module,
    #[serde(rename = "NAME")]
    Name,
    #[serde(rename = "TYPE")]
    Type,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum CacheSharingMode {
    #[serde(rename = "LOCKED")]
    Locked,
    #[serde(rename = "PRIVATE")]
    Private,
    #[serde(rename = "SHARED")]
    Shared,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum Casing {
    #[serde(rename = "CAMEL")]
    Camel,
    #[serde(rename = "FLAT")]
    Flat,
    #[serde(rename = "KEBAB")]
    Kebab,
    #[serde(rename = "PASCAL")]
    Pascal,
    #[serde(rename = "SCREAMING_SNAKE")]
    ScreamingSnake,
    #[serde(rename = "SNAKE")]
    Snake,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum ChangesetMergeConflict {
    #[serde(rename = "FAIL")]
    Fail,
    #[serde(rename = "FAIL_EARLY")]
    FailEarly,
    #[serde(rename = "LEAVE_CONFLICT_MARKERS")]
    LeaveConflictMarkers,
    #[serde(rename = "PREFER_OURS")]
    PreferOurs,
    #[serde(rename = "PREFER_THEIRS")]
    PreferTheirs,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum ChangesetsMergeConflict {
    #[serde(rename = "FAIL")]
    Fail,
    #[serde(rename = "FAIL_EARLY")]
    FailEarly,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum DiffStatKind {
    #[serde(rename = "ADDED")]
    Added,
    #[serde(rename = "MODIFIED")]
    Modified,
    #[serde(rename = "REMOVED")]
    Removed,
    #[serde(rename = "RENAMED")]
    Renamed,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum ExistsType {
    #[serde(rename = "DIRECTORY_TYPE")]
    DirectoryType,
    #[serde(rename = "REGULAR_TYPE")]
    RegularType,
    #[serde(rename = "SYMLINK_TYPE")]
    SymlinkType,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum FileType {
    #[serde(rename = "DIRECTORY")]
    Directory,
    #[serde(rename = "DIRECTORY_TYPE")]
    DirectoryType,
    #[serde(rename = "REGULAR")]
    Regular,
    #[serde(rename = "REGULAR_TYPE")]
    RegularType,
    #[serde(rename = "SYMLINK")]
    Symlink,
    #[serde(rename = "SYMLINK_TYPE")]
    SymlinkType,
    #[serde(rename = "UNKNOWN")]
    Unknown,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum ForwardLevel {
    #[serde(rename = "ANY_PROTOCOL")]
    AnyProtocol,
    #[serde(rename = "IP")]
    Ip,
    #[serde(rename = "TCP_ANY_PORT")]
    TcpAnyPort,
    #[serde(rename = "TCP_SAME_PORT")]
    TcpSamePort,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum FunctionCachePolicy {
    #[serde(rename = "DEFAULT")]
    Default,
    #[serde(rename = "NEVER")]
    Never,
    #[serde(rename = "PER_SESSION")]
    PerSession,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum GitPushDisposition {
    #[serde(rename = "CREATED")]
    Created,
    #[serde(rename = "FAST_FORWARD")]
    FastForward,
    #[serde(rename = "FORCED")]
    Forced,
    #[serde(rename = "UP_TO_DATE")]
    UpToDate,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum IdentifierWordKind {
    #[serde(rename = "ACRONYM")]
    Acronym,
    #[serde(rename = "TERM")]
    Term,
    #[serde(rename = "WORD")]
    Word,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum ImageLayerCompression {
    #[serde(rename = "ESTARGZ")]
    Estargz,
    #[serde(rename = "GZIP")]
    Gzip,
    #[serde(rename = "UNCOMPRESSED")]
    Uncompressed,
    #[serde(rename = "ZSTD")]
    Zstd,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum ImageMediaTypes {
    #[serde(rename = "DOCKER")]
    Docker,
    #[serde(rename = "OCI")]
    Oci,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum LlmContentBlockKind {
    #[serde(rename = "AUDIO")]
    Audio,
    #[serde(rename = "DOCUMENT")]
    Document,
    #[serde(rename = "IMAGE")]
    Image,
    #[serde(rename = "TEXT")]
    Text,
    #[serde(rename = "THINKING")]
    Thinking,
    #[serde(rename = "TOOL_CALL")]
    ToolCall,
    #[serde(rename = "TOOL_RESULT")]
    ToolResult,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum LlmMessageOriginKind {
    #[serde(rename = "AGENT")]
    Agent,
    #[serde(rename = "EVENT")]
    Event,
    #[serde(rename = "USER")]
    User,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum LlmMessageRole {
    #[serde(rename = "ASSISTANT")]
    Assistant,
    #[serde(rename = "SYSTEM")]
    System,
    #[serde(rename = "USER")]
    User,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum ModuleSourceExperimentalFeature {
    #[serde(rename = "SELF_CALLS")]
    SelfCalls,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum ModuleSourceKind {
    #[serde(rename = "DIR")]
    Dir,
    #[serde(rename = "DIR_SOURCE")]
    DirSource,
    #[serde(rename = "GIT")]
    Git,
    #[serde(rename = "GIT_SOURCE")]
    GitSource,
    #[serde(rename = "LOCAL")]
    Local,
    #[serde(rename = "LOCAL_SOURCE")]
    LocalSource,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum NetworkProtocol {
    #[serde(rename = "TCP")]
    Tcp,
    #[serde(rename = "UDP")]
    Udp,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum PatchConflict {
    #[serde(rename = "FAIL")]
    Fail,
    #[serde(rename = "LEAVE_CONFLICT_MARKERS")]
    LeaveConflictMarkers,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum RegistryProtocol {
    #[serde(rename = "HTTP")]
    Http,
    #[serde(rename = "HTTPS")]
    Https,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum ReturnType {
    #[serde(rename = "ANY")]
    Any,
    #[serde(rename = "FAILURE")]
    Failure,
    #[serde(rename = "SUCCESS")]
    Success,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum TypeDefKind {
    #[serde(rename = "BOOLEAN")]
    Boolean,
    #[serde(rename = "BOOLEAN_KIND")]
    BooleanKind,
    #[serde(rename = "ENUM")]
    Enum,
    #[serde(rename = "ENUM_KIND")]
    EnumKind,
    #[serde(rename = "FLOAT")]
    Float,
    #[serde(rename = "FLOAT_KIND")]
    FloatKind,
    #[serde(rename = "INPUT")]
    Input,
    #[serde(rename = "INPUT_KIND")]
    InputKind,
    #[serde(rename = "INTEGER")]
    Integer,
    #[serde(rename = "INTEGER_KIND")]
    IntegerKind,
    #[serde(rename = "INTERFACE")]
    Interface,
    #[serde(rename = "INTERFACE_KIND")]
    InterfaceKind,
    #[serde(rename = "LIST")]
    List,
    #[serde(rename = "LIST_KIND")]
    ListKind,
    #[serde(rename = "OBJECT")]
    Object,
    #[serde(rename = "OBJECT_KIND")]
    ObjectKind,
    #[serde(rename = "SCALAR")]
    Scalar,
    #[serde(rename = "SCALAR_KIND")]
    ScalarKind,
    #[serde(rename = "STRING")]
    String,
    #[serde(rename = "STRING_KIND")]
    StringKind,
    #[serde(rename = "VOID")]
    Void,
    #[serde(rename = "VOID_KIND")]
    VoidKind,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum WorkspaceCommitPickReason {
    #[serde(rename = "CONTENT")]
    Content,
    #[serde(rename = "DIRTY")]
    Dirty,
    #[serde(rename = "NONE")]
    None,
}
#[derive(Serialize, Deserialize, Clone, PartialEq, Debug)]
pub enum WorkspaceCommitPickStatus {
    #[serde(rename = "CONFLICT")]
    Conflict,
    #[serde(rename = "PICKABLE")]
    Pickable,
    #[serde(rename = "PICKED")]
    Picked,
    #[serde(rename = "REDUNDANT")]
    Redundant,
}
