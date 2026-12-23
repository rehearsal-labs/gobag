//! The child-process side of a Rust client: one JSON line in, one JSON line out.
use serde_json::{Value, json};
use std::io::{BufRead, Write};

/// An S3 error as the client reports it.
pub struct Refusal {
    pub code: Option<String>,
    pub status: Option<u16>,
    pub message: String,
}

pub type Answer = Result<Value, Refusal>;

/// The values of one operation.
pub struct Values(pub Value);

impl Values {
    pub fn get(&self, name: &str) -> Option<String> {
        self.0[name].as_str().map(String::from)
    }
    pub fn text(&self, name: &str) -> String {
        self.get(name).unwrap_or_default()
    }
    pub fn number(&self, name: &str) -> Option<i32> {
        self.0[name].as_i64().map(|value| value as i32)
    }
    pub fn pairs(&self, name: &str) -> Vec<(String, String)> {
        let pairs = self.0[name].as_object().into_iter().flatten();
        pairs.map(|(name, value)| (name.clone(), value.as_str().unwrap().to_string())).collect()
    }
    pub fn texts(&self, name: &str) -> Vec<String> {
        self.0[name].as_array().into_iter().flatten().map(|one| one.as_str().unwrap().to_string()).collect()
    }
    pub fn body(&self) -> Vec<u8> {
        std::fs::read(self.text("file")).unwrap()
    }
    pub fn save(&self, body: &[u8]) {
        std::fs::write(self.text("file"), body).unwrap()
    }
    /// Key and contents of every file in the folder.
    pub fn folder(&self) -> Vec<(String, Vec<u8>)> {
        let files = std::fs::read_dir(self.text("folder")).unwrap().map(|one| one.unwrap());
        files.map(|one| (self.text("prefix") + one.file_name().to_str().unwrap(), std::fs::read(one.path()).unwrap())).collect()
    }
}

pub async fn serve<Work: Future<Output = Answer>>(work: impl Fn(String, Values) -> Work) {
    for line in std::io::stdin().lock().lines() {
        let values: Value = serde_json::from_str(&line.unwrap()).unwrap();
        let operation = values["op"].as_str().unwrap().to_string();
        let answer = match work(operation, Values(values)).await {
            Ok(got) => json!({ "ok": if got.is_null() { json!({}) } else { got } }),
            Err(refusal) => json!({ "error": { "code": refusal.code, "status": refusal.status, "message": refusal.message } }),
        };
        println!("{answer}");
        std::io::stdout().flush().unwrap();
    }
}
