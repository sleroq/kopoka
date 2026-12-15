use std::io::Cursor;

use anyhow::{Context, Result, bail};
use base64::{Engine, engine::general_purpose::STANDARD};
use image::{DynamicImage, ImageBuffer, ImageReader, Rgba, codecs::jpeg::JpegEncoder, imageops};
use serde::Deserialize;
use takumi::{prelude::*, write_image};

#[derive(Deserialize)]
pub struct Preview {
    bot: String,
    blocks: Vec<Block>,
    #[serde(default)]
    thumbnail_max_dim: Option<u32>,
}

#[derive(Deserialize)]
#[serde(tag = "kind", rename_all = "lowercase")]
enum Block {
    Text {
        text: String,
    },
    Author {
        text: String,
    },
    Quote {
        text: String,
    },
    Media {
        image: String,
        video: bool,
        count: usize,
    },
    Caption {
        text: String,
    },
}

fn styled(node: Node, css: &str) -> Node {
    node.with_style(StyleDeclarationBlock::parse_loosy(css).into())
}

fn column(nodes: Vec<Node>, css: &str) -> Node {
    styled(
        Node::container(nodes),
        &format!("display:flex;flex-direction:column;{css}"),
    )
}

fn text(value: String, css: &str) -> Node {
    styled(
        Node::text(value),
        &format!(
            "font-size:15px;line-height:1.35;white-space:pre-wrap;overflow-wrap:anywhere;{css}"
        ),
    )
}

fn limited(value: &str, budget: &mut usize) -> String {
    let mut result = String::new();
    let mut lines = 0;
    let mut chars = value.chars();
    while *budget > 0 {
        let Some(c) = chars.next() else { return result };
        if c == '\n' {
            lines += 1;
            if lines >= 10 {
                break;
            }
        }
        result.push(c);
        *budget -= 1;
    }
    if !result.is_empty() {
        result.push('…');
    }
    result
}

fn media(encoded: &str, video: bool, count: usize) -> Result<Node> {
    let bytes = STANDARD
        .decode(encoded)
        .context("invalid preview image base64")?;
    let (img_w, img_h) = ImageReader::new(Cursor::new(&bytes))
        .with_guessed_format()
        .context("invalid preview image")?
        .into_dimensions()
        .context("invalid preview image")?;
    if img_w == 0 || img_h == 0 {
        bail!("empty preview image");
    }
    let width = 344.0;
    // Let portrait videos fill the bubble up to a 9:16 frame, then fit without cropping.
    let (max_height, fit) = if video {
        (width * 16.0 / 9.0, "contain")
    } else {
        (400.0, "cover")
    };
    let height = (width * img_h as f32 / img_w as f32).clamp(70.0, max_height);
    let mut nodes = vec![styled(
        Node::image(bytes),
        &format!("width:{width}px;height:{height}px;object-fit:{fit};flex-shrink:0"),
    )];
    if video {
        let play = r##"<svg xmlns="http://www.w3.org/2000/svg" width="52" height="52" viewBox="0 0 52 52"><circle cx="26" cy="26" r="25" fill="#14212b" fill-opacity="0.78"/><path d="M21 15v22l17-11z" fill="white"/></svg>"##;
        nodes.push(styled(Node::image(play.as_bytes().to_vec()), "position:absolute;left:50%;top:50%;margin-left:-26px;margin-top:-26px;width:52px;height:52px"));
    }
    if count > 1 {
        let arrow = r##"<svg xmlns="http://www.w3.org/2000/svg" width="32" height="32" viewBox="0 0 32 32"><circle cx="16" cy="16" r="16" fill="#14212b" fill-opacity="0.75"/><path d="m13 9 7 7-7 7" fill="none" stroke="white" stroke-width="2.5" stroke-linecap="round" stroke-linejoin="round"/></svg>"##;
        nodes.push(styled(
            Node::image(arrow.as_bytes().to_vec()),
            "position:absolute;right:8px;top:50%;margin-top:-16px;width:32px;height:32px",
        ));
        let dots: Vec<_> = (0..count.min(7))
            .map(|i| {
                styled(
                    Node::container(vec![]),
                    if i == 0 {
                        "width:6px;height:6px;border-radius:3px;background:white"
                    } else {
                        "width:6px;height:6px;border-radius:3px;background:#aab5bd"
                    },
                )
            })
            .collect();
        nodes.push(styled(Node::container(dots), "position:absolute;bottom:8px;left:50%;transform:translateX(-50%);display:flex;flex-direction:row;gap:5px;padding:5px 7px;background:rgba(20,33,43,0.75);border-radius:10px"));
    }
    Ok(column(
        nodes,
        &format!(
            "position:relative;width:{width}px;height:{height}px;background:#18252e;overflow:hidden;flex-shrink:0"
        ),
    ))
}

pub fn render(preview: Preview, fonts: &Fonts) -> Result<Vec<u8>> {
    let mut nodes = Vec::new();
    if !preview.bot.is_empty() {
        nodes.push(column(
            vec![text(
                format!("via @{}", preview.bot),
                "color:#73b9e8;font-size:13px;font-weight:bold",
            )],
            "padding:0 12px",
        ));
    }
    let mut budget = 1400;
    for block in preview.blocks {
        let is_media = matches!(&block, Block::Media { .. });
        let node = match block {
            Block::Text { text: value } => {
                let value = limited(&value, &mut budget);
                // Braille art uses U+2800 as a blank cell. Fit the rows
                // instead of wrapping them in the middle of the drawing.
                let css = if value.contains('\u{2800}') {
                    "color:#f1f4f6;overflow-wrap:normal;text-fit:shrink"
                } else {
                    "color:#f1f4f6"
                };
                text(value, css)
            }
            Block::Author { text: value } => text(
                limited(&value, &mut budget),
                "color:#75bde9;font-weight:bold",
            ),
            Block::Quote { text: value } => column(
                vec![text(limited(&value, &mut budget), "color:#d9e5ec")],
                "border-left:3px solid #6ab7e9;padding-left:10px",
            ),
            Block::Media {
                image,
                video,
                count,
            } => media(&image, video, count)?,
            Block::Caption { text: value } => text(
                limited(&value, &mut budget),
                "color:#75bde9;text-decoration:underline",
            ),
        };
        nodes.push(if is_media {
            node
        } else {
            column(vec![node], "padding:0 12px")
        });
    }
    let bubble = column(
        nodes,
        "width:344px;padding:12px 0;gap:8px;background:#253743;border-radius:14px;overflow:hidden",
    );
    let root = column(vec![bubble], "width:384px;padding:20px;background:#17252f");
    let options = RenderOptions::builder()
        .viewport(Viewport::new((Some(768), None)).with_device_pixel_ratio(2.0))
        .node(root)
        .fonts(fonts)
        .build();
    let bitmap = takumi::render(options).context("render preview")?;
    let mut large = Vec::new();
    write_image(
        &bitmap,
        &mut large,
        OutputFormat::Jpeg {
            quality: Quality::new(85),
        },
    )
    .context("encode preview JPEG")?;
    let Some(max_dim) = preview.thumbnail_max_dim.filter(|&d| d > 0) else {
        return Ok(large);
    };
    let width = bitmap.width();
    let height = bitmap.height();
    let longest = width.max(height).max(1);
    let small_w = ((width as f64 * max_dim as f64 / longest as f64).round() as u32).max(1);
    let small_h = ((height as f64 * max_dim as f64 / longest as f64).round() as u32).max(1);
    let rgba = ImageBuffer::<Rgba<u8>, _>::from_raw(width, height, bitmap.as_raw())
        .context("preview bitmap buffer mismatch")?;
    let small_bitmap = imageops::resize(&rgba, small_w, small_h, imageops::FilterType::Triangle);
    let small_rgb = DynamicImage::ImageRgba8(small_bitmap).to_rgb8();
    let mut small = Vec::new();
    JpegEncoder::new_with_quality(&mut small, 90)
        .encode_image(&small_rgb)
        .context("encode preview thumbnail JPEG")?;
    let large_len = u32::try_from(large.len()).context("preview JPEG too large")?;
    let mut packed = Vec::with_capacity(12 + large.len() + small.len());
    packed.extend_from_slice(&width.to_be_bytes());
    packed.extend_from_slice(&height.to_be_bytes());
    packed.extend_from_slice(&large_len.to_be_bytes());
    packed.extend_from_slice(&large);
    packed.extend_from_slice(&small);
    Ok(packed)
}
