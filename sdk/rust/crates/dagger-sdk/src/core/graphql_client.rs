use std::collections::HashMap;
use std::sync::Arc;

use async_trait::async_trait;
use base64::engine::general_purpose;
use base64::Engine;
use thiserror::Error;

use crate::core::connect_params::ConnectParams;
use crate::core::gql_client::{ClientConfig, GQLClient};

use super::config;
use super::gql_client::GraphQLErrorMessage;

#[async_trait]
pub trait GraphQLClient {
    async fn query(&self, query: &str) -> Result<Option<serde_json::Value>, GraphQLError>;
}

pub type DynGraphQLClient = Arc<dyn GraphQLClient + Send + Sync>;

#[derive(Debug)]
pub struct DefaultGraphQLClient {
    client: GQLClient,
}

impl DefaultGraphQLClient {
    pub fn new(conn: &ConnectParams, config: &config::Config) -> Self {
        Self::for_session(conn, config, false)
    }

    pub(crate) fn for_session(
        conn: &ConnectParams,
        config: &config::Config,
        inherited: bool,
    ) -> Self {
        Self {
            client: GQLClient::new_with_config(ClientConfig {
                endpoint: conn.url(),
                connect_timeout_ms: Some(config.timeout_ms),
                execute_timeout_ms: config.execute_timeout_ms,
                headers: Some(session_headers(
                    conn,
                    inherited && config.load_workspace_modules,
                )),
                proxy: None,
            }),
        }
    }
}

fn session_headers(conn: &ConnectParams, send_workspace_option: bool) -> HashMap<String, String> {
    let token = general_purpose::URL_SAFE.encode(format!("{}:", conn.session_token));

    let mut headers = HashMap::new();
    headers.insert("Authorization".to_string(), format!("Basic {}", token));

    if send_workspace_option {
        let metadata = serde_json::json!({
            "client_id": hex::encode(rand::random::<[u8; 16]>()),
            "client_version": crate::core::DAGGER_ENGINE_VERSION,
            "load_workspace_modules": true,
        });
        headers.insert(
            "X-Dagger-Client-Metadata".to_string(),
            general_purpose::STANDARD.encode(metadata.to_string()),
        );
    }
    headers
}

#[async_trait]
impl GraphQLClient for DefaultGraphQLClient {
    async fn query(&self, query: &str) -> Result<Option<serde_json::Value>, GraphQLError> {
        let res: Option<serde_json::Value> =
            self.client.query(query).await.map_err(map_graphql_error)?;

        return Ok(res);
    }
}

fn map_graphql_error(gql_error: crate::core::gql_client::GraphQLError) -> GraphQLError {
    let Some(json) = gql_error.json() else {
        return GraphQLError::HttpError(gql_error.message().to_string());
    };

    let Some(message) = json.first().map(|f| f.message.clone()) else {
        return GraphQLError::HttpError(gql_error.message().to_string());
    };

    GraphQLError::DomainError {
        message,
        fields: json,
    }
}

#[derive(Error, Debug)]
pub enum GraphQLError {
    #[error("http error: {0}")]
    HttpError(String),
    #[error("domain error: {message}")]
    DomainError {
        message: String,
        fields: Vec<GraphQLErrorMessage>,
    },
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn inherited_workspace_modules() {
        let conn = ConnectParams::new(1234, "token");
        let key = "X-Dagger-Client-Metadata";
        assert!(!session_headers(&conn, false).contains_key(key));
        let headers = session_headers(&conn, true);
        let data = general_purpose::STANDARD.decode(&headers[key]).unwrap();
        let metadata: serde_json::Value = serde_json::from_slice(&data).unwrap();
        assert!(!metadata["client_id"].as_str().unwrap().is_empty());
        assert_eq!(
            metadata["client_version"],
            crate::core::DAGGER_ENGINE_VERSION
        );
        assert_eq!(metadata["load_workspace_modules"], true);
    }
}
