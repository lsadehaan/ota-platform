// Draws the campaign globe: an orthographic globe on a 2D canvas (sea,
// graticule, land from the bundled Natural Earth data) and the map cells as
// glowing point sprites in WebGL on top. The browser only ever holds cells
// (at most a few tens of thousands), never single SIMs.

import { geoGraticule10, geoOrthographic, geoPath, type GeoPermissibleObjects } from "d3-geo"

export interface View {
  lat: number
  lon: number
  zoom: number // 1: the whole globe fits the canvas
}

export interface CellPoint {
  token: string
  lat: number
  lon: number
  color: [number, number, number]
  size: number // diameter in radians
  strength: number // 0-1
}

const VERT = `
precision highp float;
attribute vec2 a_ll;
attribute vec3 a_color;
attribute float a_size;
attribute float a_strength;
uniform vec2 u_c0;
uniform float u_R;
uniform vec2 u_center;
uniform vec2 u_res;
uniform float u_maxPt;
varying vec3 v_color;
varying float v_alpha;
varying float v_core;
void main() {
  float la = a_ll.x;
  float lo = a_ll.y - u_c0.y;
  float cl = cos(la);
  float x = cl * sin(lo);
  float y = cos(u_c0.x) * sin(la) - sin(u_c0.x) * cl * cos(lo);
  float z = sin(u_c0.x) * sin(la) + cos(u_c0.x) * cl * cos(lo);
  if (z < 0.0) {
    gl_Position = vec4(2.0, 2.0, 2.0, 1.0);
    gl_PointSize = 0.0;
    return;
  }
  vec2 px = u_center + vec2(x, -y) * u_R;
  vec2 clip = px / u_res * 2.0 - 1.0;
  gl_Position = vec4(clip.x, -clip.y, 0.0, 1.0);
  float d = max(a_size * u_R * (0.4 + 0.6 * z), 1.6);
  float s = min(d * 2.4, u_maxPt);
  gl_PointSize = s;
  v_core = d / s;
  v_color = a_color;
  v_alpha = a_strength * (0.4 + 0.6 * z);
}`

const FRAG = `
precision mediump float;
varying vec3 v_color;
varying float v_alpha;
varying float v_core;
void main() {
  vec2 p = gl_PointCoord * 2.0 - 1.0;
  float r = length(p);
  if (r > 1.0) discard;
  float core = 1.0 - smoothstep(v_core * 0.7, v_core, r);
  float glow = (1.0 - r) * (1.0 - r) * 0.32;
  float a = clamp((core * 0.92 + glow) * v_alpha, 0.0, 1.0);
  gl_FragColor = vec4(v_color * a, a);
}`

function shader(gl: WebGLRenderingContext, type: number, src: string): WebGLShader {
  const s = gl.createShader(type)!
  gl.shaderSource(s, src)
  gl.compileShader(s)
  if (!gl.getShaderParameter(s, gl.COMPILE_STATUS)) throw new Error(gl.getShaderInfoLog(s) || "shader")
  return s
}

export class GlobeRenderer {
  private base: HTMLCanvasElement
  private ctx: CanvasRenderingContext2D
  private gl: WebGLRenderingContext
  private prog: WebGLProgram
  private buf: WebGLBuffer
  private loc: Record<string, number> = {}
  private uni: Record<string, WebGLUniformLocation | null> = {}
  private count = 0
  private maxPt = 256
  private w = 1
  private h = 1
  private dpr = 1
  private land: GeoPermissibleObjects | null = null
  private landFine: GeoPermissibleObjects | null = null
  private raf = 0
  private onFrame?: () => void
  cells: CellPoint[] = []
  view: View = { lat: 15, lon: -40, zoom: 1 }
  /** Frame statistics, for measurements (window.__globe). */
  stats = { frames: 0, drawMs: 0, lastDrawMs: 0 }

  constructor(base: HTMLCanvasElement, glCanvas: HTMLCanvasElement, onFrame?: () => void) {
    this.base = base
    this.ctx = base.getContext("2d")!
    const gl = glCanvas.getContext("webgl", { antialias: false, premultipliedAlpha: true, alpha: true })
    if (!gl) throw new Error("This browser has no WebGL; the globe needs it.")
    this.gl = gl
    this.onFrame = onFrame
    const prog = gl.createProgram()!
    gl.attachShader(prog, shader(gl, gl.VERTEX_SHADER, VERT))
    gl.attachShader(prog, shader(gl, gl.FRAGMENT_SHADER, FRAG))
    gl.linkProgram(prog)
    if (!gl.getProgramParameter(prog, gl.LINK_STATUS)) throw new Error(gl.getProgramInfoLog(prog) || "link")
    this.prog = prog
    this.buf = gl.createBuffer()!
    for (const a of ["a_ll", "a_color", "a_size", "a_strength"]) this.loc[a] = gl.getAttribLocation(prog, a)
    for (const u of ["u_c0", "u_R", "u_center", "u_res", "u_maxPt"]) this.uni[u] = gl.getUniformLocation(prog, u)
    const range = gl.getParameter(gl.ALIASED_POINT_SIZE_RANGE) as Float32Array
    this.maxPt = range ? range[1] : 64
  }

  setLand(coarse: GeoPermissibleObjects, fine?: GeoPermissibleObjects) {
    this.land = coarse
    if (fine) this.landFine = fine
    this.draw()
  }

  setSize(w: number, h: number, dpr: number) {
    this.w = w
    this.h = h
    this.dpr = dpr
    for (const c of [this.base, this.gl.canvas as HTMLCanvasElement]) {
      c.width = Math.round(w * dpr)
      c.height = Math.round(h * dpr)
    }
    this.draw()
  }

  setView(v: View) {
    this.view = { lat: Math.max(-85, Math.min(85, v.lat)), lon: ((((v.lon + 180) % 360) + 360) % 360) - 180, zoom: v.zoom }
    this.draw()
  }

  setCells(cells: CellPoint[]) {
    this.cells = cells
    const data = new Float32Array(cells.length * 7)
    const d2r = Math.PI / 180
    cells.forEach((c, i) => {
      const o = i * 7
      data[o] = c.lat * d2r
      data[o + 1] = c.lon * d2r
      data[o + 2] = c.color[0]
      data[o + 3] = c.color[1]
      data[o + 4] = c.color[2]
      data[o + 5] = c.size
      data[o + 6] = c.strength
    })
    const gl = this.gl
    gl.bindBuffer(gl.ARRAY_BUFFER, this.buf)
    gl.bufferData(gl.ARRAY_BUFFER, data, gl.DYNAMIC_DRAW)
    this.count = cells.length
    this.draw()
  }

  /** Globe radius in CSS pixels. */
  radius(): number {
    return 0.46 * Math.min(this.w, this.h) * this.view.zoom
  }

  /** Angular radius of the visible part of the globe, in degrees (90: a hemisphere). */
  visibleRadius(): number {
    const r = this.radius()
    const half = Math.hypot(this.w, this.h) / 2
    if (r <= half) return 90
    return (Math.asin(half / r) * 180) / Math.PI
  }

  private projection() {
    return geoOrthographic()
      .rotate([-this.view.lon, -this.view.lat])
      .scale(this.radius() * this.dpr)
      .translate([(this.w * this.dpr) / 2, (this.h * this.dpr) / 2])
      .clipAngle(90)
      .precision(0.3)
  }

  /** Screen position (CSS px) of a point, or null on the far side. */
  project(lat: number, lon: number): { x: number; y: number } | null {
    const d2r = Math.PI / 180
    const la = lat * d2r
    const lo = (lon - this.view.lon) * d2r
    const l0 = this.view.lat * d2r
    const cl = Math.cos(la)
    const z = Math.sin(l0) * Math.sin(la) + Math.cos(l0) * cl * Math.cos(lo)
    if (z < 0) return null
    const x = cl * Math.sin(lo)
    const y = Math.cos(l0) * Math.sin(la) - Math.sin(l0) * cl * Math.cos(lo)
    const r = this.radius()
    return { x: this.w / 2 + x * r, y: this.h / 2 - y * r }
  }

  /** Position under a screen point (CSS px), or null off the globe. */
  invert(x: number, y: number): [number, number] | null {
    const p = this.projection().invert!([x * this.dpr, y * this.dpr])
    if (!p) return null
    const back = this.project(p[1], p[0])
    if (!back || Math.hypot(back.x - x, back.y - y) > 1) return null
    return [p[1], p[0]]
  }

  /** The cell drawn nearest to a screen point within its dot, if any. */
  pick(x: number, y: number): CellPoint | null {
    const r = this.radius()
    let best: CellPoint | null = null
    let bestD = Infinity
    for (const c of this.cells) {
      const p = this.project(c.lat, c.lon)
      if (!p) continue
      const d = Math.hypot(p.x - x, p.y - y)
      const reach = Math.max(6, (c.size * r) / 2 + 3)
      if (d < reach && d < bestD) {
        best = c
        bestD = d
      }
    }
    return best
  }

  draw() {
    if (this.raf) return
    this.raf = requestAnimationFrame(() => {
      this.raf = 0
      this.render()
    })
  }

  private render() {
    const t0 = performance.now()
    const { ctx } = this
    const W = this.w * this.dpr
    const H = this.h * this.dpr
    const R = this.radius() * this.dpr
    const cx = W / 2
    const cy = H / 2
    ctx.clearRect(0, 0, W, H)

    // Atmosphere and sea.
    const atmo = ctx.createRadialGradient(cx, cy, R * 0.97, cx, cy, R * 1.1)
    atmo.addColorStop(0, "rgba(70,217,255,0.22)")
    atmo.addColorStop(1, "rgba(70,217,255,0)")
    ctx.fillStyle = atmo
    ctx.beginPath()
    ctx.arc(cx, cy, R * 1.1, 0, Math.PI * 2)
    ctx.fill()
    const sea = ctx.createRadialGradient(cx - R * 0.24, cy - R * 0.3, R * 0.1, cx, cy, R * 1.05)
    sea.addColorStop(0, "#0f1b30")
    sea.addColorStop(1, "#070c17")
    ctx.fillStyle = sea
    ctx.strokeStyle = "#1a2740"
    ctx.lineWidth = this.dpr
    ctx.beginPath()
    ctx.arc(cx, cy, R, 0, Math.PI * 2)
    ctx.fill()
    ctx.stroke()

    const proj = this.projection()
    const path = geoPath(proj, ctx)
    ctx.beginPath()
    path(geoGraticule10())
    ctx.strokeStyle = "#14203a"
    ctx.lineWidth = this.dpr
    ctx.stroke()
    const land = this.view.zoom > 2.2 && this.landFine ? this.landFine : this.land
    if (land) {
      ctx.beginPath()
      path(land)
      ctx.fillStyle = "#13233c"
      ctx.fill()
      ctx.strokeStyle = "#24406a"
      ctx.lineWidth = this.dpr * 0.8
      ctx.stroke()
    }

    // Cells.
    const gl = this.gl
    gl.viewport(0, 0, W, H)
    gl.clearColor(0, 0, 0, 0)
    gl.clear(gl.COLOR_BUFFER_BIT)
    if (this.count > 0) {
      gl.useProgram(this.prog)
      gl.enable(gl.BLEND)
      gl.blendFunc(gl.ONE, gl.ONE_MINUS_SRC_ALPHA)
      gl.bindBuffer(gl.ARRAY_BUFFER, this.buf)
      const stride = 7 * 4
      const attr = (name: string, size: number, offset: number) => {
        const l = this.loc[name]
        gl.enableVertexAttribArray(l)
        gl.vertexAttribPointer(l, size, gl.FLOAT, false, stride, offset * 4)
      }
      attr("a_ll", 2, 0)
      attr("a_color", 3, 2)
      attr("a_size", 1, 5)
      attr("a_strength", 1, 6)
      const d2r = Math.PI / 180
      gl.uniform2f(this.uni.u_c0, this.view.lat * d2r, this.view.lon * d2r)
      gl.uniform1f(this.uni.u_R, R)
      gl.uniform2f(this.uni.u_center, cx, cy)
      gl.uniform2f(this.uni.u_res, W, H)
      gl.uniform1f(this.uni.u_maxPt, this.maxPt)
      gl.drawArrays(gl.POINTS, 0, this.count)
    }
    const ms = performance.now() - t0
    this.stats.frames++
    this.stats.lastDrawMs = ms
    this.stats.drawMs += ms
    this.onFrame?.()
  }

  destroy() {
    if (this.raf) cancelAnimationFrame(this.raf)
    const ext = this.gl.getExtension("WEBGL_lose_context")
    ext?.loseContext()
  }
}
