import AppKit

// The five bars use the same proportions as the shared client's wave mark.
let dir = URL(fileURLWithPath: CommandLine.arguments[1])
for points in [16, 32, 128, 256, 512] {
    for scale in 1...2 {
        let px = points * scale
        let bitmap = NSBitmapImageRep(bitmapDataPlanes: nil, pixelsWide: px, pixelsHigh: px, bitsPerSample: 8,
            samplesPerPixel: 4, hasAlpha: true, isPlanar: false, colorSpaceName: .deviceRGB, bytesPerRow: 0, bitsPerPixel: 0)!
        NSGraphicsContext.saveGraphicsState()
        let g = NSGraphicsContext(bitmapImageRep: bitmap)!
        NSGraphicsContext.current = g
        g.cgContext.scaleBy(x: CGFloat(px) / 1024, y: CGFloat(px) / 1024)
        let tile = NSBezierPath(roundedRect: CGRect(x: 95, y: 95, width: 834, height: 834), xRadius: 192, yRadius: 192)
        let gradient = NSGradient(starting: NSColor(srgbRed: 0.21, green: 0.61, blue: 0.96, alpha: 1),
                                  ending: NSColor(srgbRed: 0.15, green: 0.34, blue: 0.86, alpha: 1))!
        gradient.draw(in: tile, angle: -55)
        NSColor.white.setFill()
        for (index, height) in [150, 404, 586, 324, 194].enumerated() {
            let rect = CGRect(x: 226 + index * 126, y: 512 - height / 2, width: 68, height: height)
            NSBezierPath(roundedRect: rect, xRadius: 34, yRadius: 34).fill()
        }
        NSGraphicsContext.restoreGraphicsState()
        let suffix = scale == 1 ? "" : "@2x"
        let path = dir.appendingPathComponent("icon_\(points)x\(points)\(suffix).png")
        try bitmap.representation(using: .png, properties: [:])!.write(to: path)
    }
}
