mod card;
mod preview;

use std::io::{self, Read, Write};

use anyhow::{Context, Result};
use takumi::prelude::{FontResource, Fonts};

const SERVER_MAGIC: &[u8; 4] = b"KPR1";

fn main() {
    if let Err(error) = run() {
        eprintln!("kopoka-render: {error:#}");
        std::process::exit(1);
    }
}

fn load_fonts() -> Result<Fonts> {
    let mut fonts = Fonts::default();
    for bytes in [
        include_bytes!("../assets/fonts/Inter-Regular.ttf").as_slice(),
        include_bytes!("../assets/fonts/Inter-Bold.ttf").as_slice(),
        include_bytes!("../assets/fonts/NotoSans-Regular.ttf").as_slice(),
        include_bytes!("../assets/fonts/NotoSansCJKsc-Regular.otf").as_slice(),
        include_bytes!("../assets/fonts/NotoSansMath-Regular.ttf").as_slice(),
        include_bytes!("../assets/fonts/NotoColorEmoji.ttf").as_slice(),
        include_bytes!("../assets/fonts/NotoSansSymbols2-Regular.ttf").as_slice(),
        include_bytes!("../assets/fonts/NotoSansArabic[wght].ttf").as_slice(),
    ] {
        fonts
            .register(FontResource::new(bytes))
            .context("register embedded font")?;
    }
    Ok(fonts)
}

fn render_payload(input: &[u8], fonts: &Fonts) -> Result<Vec<u8>> {
    let request: serde_json::Value = serde_json::from_slice(input)?;
    if let Some(preview) = request.get("preview") {
        preview::render(serde_json::from_value(preview.clone())?, fonts)
    } else {
        card::render(serde_json::from_value(request)?, fonts)
    }
}

fn run_server() -> Result<()> {
    let fonts = load_fonts()?;
    let mut stdin = io::stdin().lock();
    let mut stdout = io::stdout().lock();
    stdout.write_all(SERVER_MAGIC)?;
    stdout.flush()?;

    let mut header = [0u8; 4];
    loop {
        match stdin.read_exact(&mut header) {
            Ok(()) => {}
            Err(err) if err.kind() == io::ErrorKind::UnexpectedEof => return Ok(()),
            Err(err) => return Err(err.into()),
        }
        let len = u32::from_be_bytes(header) as usize;
        let mut input = vec![0u8; len];
        stdin.read_exact(&mut input)?;
        match render_payload(&input, &fonts) {
            Ok(data) => {
                let size = u32::try_from(data.len()).context("render output too large")?;
                stdout.write_all(&[0])?;
                stdout.write_all(&size.to_be_bytes())?;
                stdout.write_all(&data)?;
            }
            Err(err) => {
                let msg = format!("{err:#}");
                let bytes = msg.as_bytes();
                let size = u32::try_from(bytes.len()).unwrap_or(u32::MAX);
                stdout.write_all(&[1])?;
                stdout.write_all(&size.to_be_bytes())?;
                stdout.write_all(&bytes[..size as usize])?;
            }
        }
        stdout.flush()?;
    }
}

fn run() -> Result<()> {
    match std::env::args().nth(1).as_deref() {
        Some("--server-check") => {
            let mut stdout = io::stdout().lock();
            stdout.write_all(SERVER_MAGIC)?;
            stdout.flush()?;
            return Ok(());
        }
        Some("--server") => return run_server(),
        _ => {}
    }
    let fonts = load_fonts()?;
    let mut input = Vec::new();
    io::stdin().read_to_end(&mut input)?;
    let output = render_payload(&input, &fonts)?;
    io::stdout().lock().write_all(&output)?;
    Ok(())
}
